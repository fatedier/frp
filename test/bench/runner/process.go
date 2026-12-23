package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fatedier/frp/test/bench/metrics"
)

type Binaries struct {
	FRPS, FRPC string
}

func (b Binaries) Version(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var versions [2]string
	for i, path := range []string{b.FRPS, b.FRPC} {
		bin, err := exec.LookPath(path)
		if err != nil {
			return "", err
		}
		out, err := command(ctx, "", bin, "-v").Output()
		if err != nil {
			return "", fmt.Errorf("%s -v: %w", path, err)
		}
		versions[i] = strings.Join(strings.Fields(string(out)), " ")
		if versions[i] == "" {
			return "", fmt.Errorf("%s -v returned no version", path)
		}
	}
	if versions[0] == versions[1] {
		return versions[0], nil
	}
	return "frps=" + versions[0] + " frpc=" + versions[1], nil
}

type Transport struct {
	Mux, Encrypt, Compress bool
	Pool                   int
	RTT                    time.Duration
	Protocol, ProxyType    string
	HTTPDomain             string
	Netns                  bool
}

type Pair struct {
	Target                           string
	Server, Client                   metrics.Endpoint
	serverPID, clientPID, visitorPID int
}

type CPU struct {
	Server, Client float64
}

func (p *Pair) CPU(ctx context.Context) (CPU, error) {
	return p.cpu(ctx, metrics.CPUSeconds)
}

func (p *Pair) cpu(ctx context.Context, read func(context.Context, int) (float64, error)) (CPU, error) {
	s, err := read(ctx, p.serverPID)
	if err != nil {
		return CPU{}, fmt.Errorf("frps CPU: %w", err)
	}
	c, err := read(ctx, p.clientPID)
	if err != nil {
		return CPU{}, fmt.Errorf("frpc CPU: %w", err)
	}
	if p.visitorPID != 0 {
		v, err := read(ctx, p.visitorPID)
		if err != nil {
			return CPU{}, fmt.Errorf("visitor frpc CPU: %w", err)
		}
		c += v
	}
	return CPU{s, c}, nil
}

func (p *Pair) AddCPU(ctx context.Context, before CPU, values map[string]float64) error {
	after, err := p.CPU(ctx)
	if err != nil {
		return err
	}
	values["frps-cpu-s"] = after.Server - before.Server
	values["frpc-cpu-s"] = after.Client - before.Client
	return nil
}

type cappedLog struct{ buf bytes.Buffer }

func (l *cappedLog) Write(data []byte) (int, error) {
	const limit = 8192
	_, _ = l.buf.Write(data[:min(len(data), limit-l.buf.Len())])
	return len(data), nil
}

type session struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup
	logs   []*cappedLog
}

func command(ctx context.Context, ns, bin string, args ...string) *exec.Cmd {
	if ns != "" {
		args = append([]string{"netns", "exec", ns, bin}, args...)
		bin = "ip"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	// frpc otherwise picks up the host's http_proxy even for a local tunnel.
	cmd.Env = append(os.Environ(), "http_proxy=", "GOMAXPROCS="+strconv.Itoa(runtime.GOMAXPROCS(0)))
	return cmd
}

func (s *session) start(ns, bin string, args ...string) (int, error) {
	cmd := command(s.ctx, ns, bin, args...)
	log := &cappedLog{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	s.logs = append(s.logs, log)
	s.wg.Go(func() {
		err := cmd.Wait()
		s.cancel(fmt.Errorf("%s exited unexpectedly (%v)", bin, err))
	})
	return cmd.Process.Pid, nil
}

func (s *session) finish(err error) error {
	if cause := context.Cause(s.ctx); cause != nil {
		err = errors.Join(err, cause)
	}
	s.cancel(nil)
	s.wg.Wait()
	if err != nil {
		for _, log := range s.logs {
			if log.buf.Len() > 0 {
				err = fmt.Errorf("%w\n%s", err, log.buf.String())
			}
		}
	}
	return err
}

func loopback(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

const (
	DefaultHTTPDomain = "bench.local"
	UDPPing           = "FRPBENCHPING"
	UDPPong           = "FRPBENCHPONG"
)

func (t Transport) domain() string {
	if t.HTTPDomain != "" {
		return t.HTTPDomain
	}
	return DefaultHTTPDomain
}

// Reserve distinct port numbers until the full set is chosen. UDP listeners
// must also be available on the tunnel or proxy port when applicable.
func freePorts(ctx context.Context, t Transport) ([5]int, error) {
	var ports [5]int
	var lc net.ListenConfig
	count := 4
	if t.ProxyType == "sudp" {
		count++
	}
	for i := range count {
		udp := (i == 0 && (t.Protocol == "kcp" || t.Protocol == "quic")) ||
			(i == 1 && (t.ProxyType == "udp" || t.ProxyType == "sudp"))
		for attempt := 0; ; attempt++ {
			l, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
			if err != nil {
				return ports, err
			}
			defer l.Close()
			ports[i] = l.Addr().(*net.TCPAddr).Port
			if udp {
				pc, err := lc.ListenPacket(ctx, "udp4", loopback(ports[i]))
				if err != nil {
					if attempt < 9 && ctx.Err() == nil {
						continue
					}
					return ports, err
				}
				defer pc.Close()
			}
			break
		}
	}
	return ports, nil
}

func configs(t Transport, addr string, ports [5]int, backend int) (server, client, visitor string) {
	common := func(port int) string {
		cfg := fmt.Sprintf(`log.level = "error"
metricsServer.addr = "127.0.0.1"
metricsServer.port = %d
metricsServer.pprofEnable = true
`, port)
		// QUIC multiplexes native streams over its own TLS connection.
		if t.Protocol != "quic" {
			cfg += fmt.Sprintf("transport.tcpMux = %t\n", t.Mux)
		}
		return cfg
	}
	server = common(ports[2]) + fmt.Sprintf(`bindAddr = %q
bindPort = %d
proxyBindAddr = "127.0.0.1"
transport.maxPoolCount = 32
`, addr, ports[0])
	if t.Protocol == "kcp" || t.Protocol == "quic" {
		server += fmt.Sprintf("%sBindPort = %d\n", t.Protocol, ports[0])
	}
	if t.ProxyType == "http" {
		server += fmt.Sprintf("vhostHTTPPort = %d\n", ports[1])
	}
	connection := fmt.Sprintf(`serverAddr = %q
serverPort = %d
transport.poolCount = %d
`, addr, ports[0], t.Pool)
	if t.Protocol != "" {
		connection += fmt.Sprintf("transport.protocol = %q\n", t.Protocol)
	}
	proxy := t.ProxyType
	if proxy == "" {
		proxy = "tcp"
	}
	client = common(ports[3]) + connection + fmt.Sprintf(`
[[proxies]]
name = "bench"
type = %q
localIP = "127.0.0.1"
localPort = %d
`, proxy, backend)
	switch proxy {
	case "http":
		client += fmt.Sprintf("customDomains = [%q]\n", t.domain())
	case "sudp":
		sudpSecret := rand.Text()
		client += fmt.Sprintf("secretKey = %q\n", sudpSecret)
		visitor = common(ports[4]) + connection + fmt.Sprintf(`
[[visitors]]
name = "bench-visitor"
type = "sudp"
serverName = "bench"
secretKey = %q
bindAddr = "127.0.0.1"
bindPort = %d
`, sudpSecret, ports[1])
	default:
		client += fmt.Sprintf("remotePort = %d\n", ports[1])
	}
	client += fmt.Sprintf(`transport.useEncryption = %t
transport.useCompression = %t
`, t.Encrypt, t.Compress)
	return server, client, visitor
}

func probeHTTP(ctx context.Context, addr, domain string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		return err
	}
	req.Host = domain
	tr := http.Transport{DisableKeepAlives: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP readiness returned %s", resp.Status)
	}
	return nil
}

func probeUDP(ctx context.Context, addr string) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "udp4", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := c.SetDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		return err
	}
	if _, err := c.Write([]byte(UDPPing)); err != nil {
		return err
	}
	var buf [len(UDPPong) + 1]byte
	n, err := c.Read(buf[:])
	if err != nil {
		return err
	}
	if string(buf[:n]) != UDPPong {
		return errors.New("invalid UDP readiness reply")
	}
	return nil
}

// Probe also runs inside each isolated namespace, keeping both metrics endpoints
// on loopback. A proxy readiness connection sends no partial application frame.
func Probe(ctx context.Context, kind, addr string) error {
	if kind == "health" {
		return metrics.Endpoint("http://" + addr).Ready(ctx)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp4", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (t Transport) waitReady(ctx context.Context, ns, kind, addr string) error {
	timeout := 10 * time.Second
	if ns != "" && t.Netns {
		// Allow for retransmissions during weak-net handshakes.
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var err error
		switch {
		case ns != "":
			_, err = helper(ctx, ns, kind, addr)
		case kind == "probe" && t.ProxyType == "http":
			err = probeHTTP(ctx, addr, t.domain())
		case kind == "probe" && (t.ProxyType == "udp" || t.ProxyType == "sudp"):
			err = probeUDP(ctx, addr)
		default:
			err = Probe(ctx, kind, addr)
		}
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s on %s: %w", kind, addr, err)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func (b Binaries) WithPair(ctx context.Context, t Transport, backend int, run func(context.Context, *Pair) error) (err error) {
	dir, err := os.MkdirTemp("", "frp-bench-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	s := &session{}
	s.ctx, s.cancel = context.WithCancelCause(ctx)
	defer func() { err = s.finish(err) }()

	addr, serverNS, clientNS := "127.0.0.1", "", ""
	ports := [5]int{19100, 19101, 19102, 19103}
	if t.RTT > 0 || t.Netns {
		if t.ProxyType != "" && t.ProxyType != "tcp" {
			return errors.New("the namespace source requires a TCP proxy")
		}
		addr, serverNS, clientNS = serverIP, nsServer, nsClient
		self, err := os.Executable()
		if err != nil {
			return err
		}
		if _, err := s.start(clientNS, self, "source", loopback(backend)); err != nil {
			return err
		}
		if err := t.waitReady(s.ctx, clientNS, "probe", loopback(backend)); err != nil {
			return err
		}
	} else {
		ports, err = freePorts(s.ctx, t)
		if err != nil {
			return err
		}
	}

	server, client, visitor := configs(t, addr, ports, backend)
	launch := func(bin, ns, name, cfg string, port int) (int, error) {
		path := filepath.Join(dir, name+".toml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			return 0, err
		}
		pid, err := s.start(ns, bin, "-c", path)
		if err != nil {
			return 0, err
		}
		if err := t.waitReady(s.ctx, ns, "health", loopback(port)); err != nil {
			return 0, fmt.Errorf("%s startup requires metricsServer with /healthz and /metrics: %w", name, err)
		}
		return pid, nil
	}
	p := &Pair{
		Target: loopback(ports[1]),
		Server: metrics.Endpoint("http://" + loopback(ports[2])),
		Client: metrics.Endpoint("http://" + loopback(ports[3])),
	}
	p.serverPID, err = launch(b.FRPS, serverNS, "frps", server, ports[2])
	if err != nil {
		return err
	}
	p.clientPID, err = launch(b.FRPC, clientNS, "frpc", client, ports[3])
	if err != nil {
		return err
	}
	if visitor != "" {
		p.visitorPID, err = launch(b.FRPC, clientNS, "visitor", visitor, ports[4])
		if err != nil {
			return err
		}
	}
	if err := t.waitReady(s.ctx, serverNS, "probe", p.Target); err != nil {
		return err
	}
	return run(s.ctx, p)
}

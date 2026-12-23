package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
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
}

type Pair struct {
	Target               string
	Server, Client       metrics.Endpoint
	serverPID, clientPID int
}

type CPU struct {
	Server, Client float64
}

func (p *Pair) CPU(ctx context.Context) (CPU, error) {
	s, err := metrics.CPUSeconds(ctx, p.serverPID)
	if err != nil {
		return CPU{}, fmt.Errorf("frps CPU: %w", err)
	}
	c, err := metrics.CPUSeconds(ctx, p.clientPID)
	if err != nil {
		return CPU{}, fmt.Errorf("frpc CPU: %w", err)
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

// Hold all listeners until every port is chosen to avoid duplicates in a pair.
func freePorts(ctx context.Context) ([4]int, error) {
	var ports [4]int
	var lc net.ListenConfig
	for i := range ports {
		l, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			return ports, err
		}
		defer l.Close()
		ports[i] = l.Addr().(*net.TCPAddr).Port
	}
	return ports, nil
}

const commonConfig = `log.level = "error"
metricsServer.addr = "127.0.0.1"
metricsServer.port = %d
metricsServer.pprofEnable = true
transport.tcpMux = %t
`

func configs(t Transport, addr string, ports [4]int, backend int) (string, string) {
	server := fmt.Sprintf(commonConfig, ports[2], t.Mux) + fmt.Sprintf(`bindAddr = %q
bindPort = %d
proxyBindAddr = "127.0.0.1"
transport.maxPoolCount = 32
`, addr, ports[0])
	client := fmt.Sprintf(commonConfig, ports[3], t.Mux) + fmt.Sprintf(`serverAddr = %q
serverPort = %d
transport.poolCount = %d

[[proxies]]
name = "bench"
type = "tcp"
localIP = "127.0.0.1"
localPort = %d
remotePort = %d
transport.useEncryption = %t
transport.useCompression = %t
`, addr, ports[0], t.Pool, backend, ports[1], t.Encrypt, t.Compress)
	return server, client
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

func waitReady(ctx context.Context, ns, kind, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		var err error
		if ns == "" {
			err = Probe(ctx, kind, addr)
		} else {
			_, err = helper(ctx, ns, kind, addr)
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
	ports := [4]int{19100, 19101, 19102, 19103}
	if t.RTT > 0 {
		addr, serverNS, clientNS = serverIP, nsServer, nsClient
		self, err := os.Executable()
		if err != nil {
			return err
		}
		if _, err := s.start(clientNS, self, "source", loopback(backend)); err != nil {
			return err
		}
		if err := waitReady(s.ctx, clientNS, "probe", loopback(backend)); err != nil {
			return err
		}
	} else {
		ports, err = freePorts(s.ctx)
		if err != nil {
			return err
		}
	}

	server, client := configs(t, addr, ports, backend)
	launch := func(bin, ns, name, cfg string, port int) (int, error) {
		path := filepath.Join(dir, name+".toml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			return 0, err
		}
		pid, err := s.start(ns, bin, "-c", path)
		if err != nil {
			return 0, err
		}
		if err := waitReady(s.ctx, ns, "health", loopback(port)); err != nil {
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
	if err := waitReady(s.ctx, serverNS, "probe", p.Target); err != nil {
		return err
	}
	return run(s.ctx, p)
}

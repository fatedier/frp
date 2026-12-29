package runner

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fatedier/frp/pkg/config"
	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestStartupFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh and false utilities")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b := Binaries{FRPS: "false", FRPC: "false"}
	err := b.WithPair(ctx, Transport{Mux: true}, 17001, func(context.Context, *Pair) error {
		t.Fatal("load started without a healthy server")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "metricsServer") || !strings.Contains(err.Error(), "exited unexpectedly") {
		t.Fatalf("missing startup diagnostics: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("temporary files after failure: %v, %v", files, err)
	}
}

func TestSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh and false utilities")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s := &session{}
	s.ctx, s.cancel = context.WithCancelCause(ctx)
	if _, err := s.start("", "sh", "-c", "echo output; echo diagnostic >&2; exit 7"); err != nil {
		t.Fatal(err)
	}
	<-s.ctx.Done()
	err := s.finish(nil)
	if err == nil || !strings.Contains(err.Error(), "output") || !strings.Contains(err.Error(), "diagnostic") {
		t.Fatalf("lost child output: %v", err)
	}
}

func TestNetemDelay(t *testing.T) {
	want := Netem{RTT: 50 * time.Millisecond}
	for _, delay := range []string{"25ms", "25.0ms", "25000us"} {
		if !hasNetem("qdisc netem 8001: root refcnt 2 limit 1000 delay "+delay+"\n", want) {
			t.Errorf("rejected %q", delay)
		}
	}
	for _, output := range []string{"qdisc noqueue 0: root", "qdisc netem 8001: root delay 50ms", "qdisc netem 8001: root delay"} {
		if hasNetem(output, want) {
			t.Errorf("accepted %q", output)
		}
	}
}

func TestTransportConfigs(t *testing.T) {
	ports := [5]int{19100, 19101, 19102, 19103, 19105}
	for _, tc := range []struct {
		name string
		Transport
	}{
		{"tcp", Transport{Protocol: "tcp", ProxyType: "tcp", Mux: true}},
		{"kcp-mux", Transport{Protocol: "kcp", Mux: true}},
		{"kcp-nomux", Transport{Protocol: "kcp"}},
		{"quic", Transport{Protocol: "quic"}},
		{"http", Transport{ProxyType: "http"}},
		{"http-custom-domain", Transport{ProxyType: "http", HTTPDomain: "custom.example"}},
		{"udp", Transport{ProxyType: "udp"}},
		{"sudp", Transport{ProxyType: "sudp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, client, visitor := configs(tc.Transport, serverIP, ports, 19104)
			var s v1.ServerConfig
			var c v1.ClientConfig
			if err := config.LoadConfigure([]byte(server), &s, true, "toml"); err != nil {
				t.Fatal(err)
			}
			if err := config.LoadConfigure([]byte(client), &c, true, "toml"); err != nil {
				t.Fatal(err)
			}
			if s.BindAddr != serverIP || s.BindPort != ports[0] || s.MetricsServer.Port != ports[2] ||
				c.ServerAddr != serverIP || c.ServerPort != ports[0] || c.MetricsServer.Port != ports[3] ||
				c.Transport.Protocol != tc.Protocol || len(c.Proxies) != 1 || len(c.Visitors) != 0 {
				t.Fatalf("invalid server or provider configuration:\n%s%s", server, client)
			}
			if (s.KCPBindPort == ports[0]) != (tc.Protocol == "kcp") ||
				(s.QUICBindPort == ports[0]) != (tc.Protocol == "quic") {
				t.Errorf("incorrect tunnel listener:\n%s", server)
			}
			for _, mux := range []*bool{s.Transport.TCPMux, c.Transport.TCPMux} {
				if tc.Protocol == "quic" && mux != nil || tc.Protocol != "quic" && (mux == nil || *mux != tc.Mux) {
					t.Errorf("unexpected tcpMux for %q", tc.Protocol)
				}
			}
			base := c.Proxies[0].GetBaseConfig()
			if base.Name != "bench" || base.LocalIP != "127.0.0.1" || base.LocalPort != 19104 ||
				(tc.ProxyType != "" && base.Type != tc.ProxyType) || (visitor != "") != (tc.ProxyType == "sudp") {
				t.Fatalf("invalid proxy configuration:\n%s%s", client, visitor)
			}
			switch p := c.Proxies[0].ProxyConfigurer.(type) {
			case *v1.TCPProxyConfig:
				if p.RemotePort != ports[1] {
					t.Error("wrong TCP port")
				}
			case *v1.UDPProxyConfig:
				if p.RemotePort != ports[1] {
					t.Error("wrong UDP port")
				}
			case *v1.HTTPProxyConfig:
				domain := tc.HTTPDomain
				if domain == "" {
					domain = "bench.local"
				}
				if s.VhostHTTPPort != ports[1] || len(p.CustomDomains) != 1 || p.CustomDomains[0] != domain {
					t.Errorf("invalid HTTP route:\n%s%s", server, client)
				}
			case *v1.SUDPProxyConfig:
				var v v1.ClientConfig
				if err := config.LoadConfigure([]byte(visitor), &v, true, "toml"); err != nil {
					t.Fatal(err)
				}
				if v.ServerAddr != serverIP || v.ServerPort != ports[0] || v.MetricsServer.Port != ports[4] ||
					len(v.Proxies) != 0 || len(v.Visitors) != 1 {
					t.Fatalf("invalid visitor configuration:\n%s", visitor)
				}
				b := v.Visitors[0].GetBaseConfig()
				if b.Type != "sudp" || b.ServerName != p.Name || b.SecretKey != p.Secretkey || b.SecretKey == "" ||
					b.BindAddr != "127.0.0.1" || b.BindPort != ports[1] {
					t.Error("invalid SUDP route")
				}
				_, next, _ := configs(tc.Transport, serverIP, ports, 19104)
				if strings.Contains(next, b.SecretKey) {
					t.Error("SUDP key reused across pairs")
				}
			default:
				t.Errorf("unexpected proxy type %q", base.Type)
			}
		})
	}
}

func TestHTTPReadiness(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "bench.local" || r.Method != http.MethodGet || r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	addr := s.Listener.Addr().String()
	if err := (Transport{ProxyType: "http"}).waitReady(t.Context(), "", "probe", addr); err != nil {
		t.Fatal(err)
	}
	if err := probeHTTP(t.Context(), addr, "other.example"); err == nil {
		t.Fatal("accepted HTTP 404")
	}
}

func TestUDPReadiness(t *testing.T) {
	for _, proxy := range []string{"udp", "sudp"} {
		ports, err := freePorts(t.Context(), Transport{ProxyType: proxy})
		if err != nil {
			t.Fatal(err)
		}
		if (ports[4] != 0) != (proxy == "sudp") {
			t.Fatalf("unexpected visitor metrics port for %s", proxy)
		}
		addr := loopback(ports[1])
		var lc net.ListenConfig
		c, err := lc.ListenPacket(t.Context(), "udp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			var buf [64]byte
			for _, reply := range []string{"FRPBENCHPONG", "FRPBENCHPONG!"} {
				n, peer, err := c.ReadFrom(buf[:])
				if err != nil {
					done <- err
					return
				}
				if string(buf[:n]) != "FRPBENCHPING" {
					t.Error("wrong readiness ping")
				}
				if _, err := c.WriteTo([]byte(reply), peer); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		if err := (Transport{ProxyType: proxy}).waitReady(ctx, "", "probe", addr); err != nil {
			t.Fatal(err)
		}
		if err := probeUDP(ctx, addr); err == nil {
			t.Fatal("accepted a reply with trailing data")
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestPairCPU(t *testing.T) {
	read := func(_ context.Context, pid int) (float64, error) {
		return float64(pid), nil
	}
	for _, visitor := range []int{0, 3} {
		p := Pair{serverPID: 1, clientPID: 2, visitorPID: visitor}
		got, err := p.cpu(t.Context(), read)
		if err != nil || got.Server != 1 || got.Client != float64(2+visitor) {
			t.Errorf("unexpected CPU sum with visitor PID %d: %+v, %v", visitor, got, err)
		}
	}
}

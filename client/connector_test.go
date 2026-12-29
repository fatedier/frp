// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fmux "github.com/fatedier/yamux"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/transport"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
)

func TestConnectorYamuxConfig(t *testing.T) {
	c := &defaultConnectorImpl{ctx: t.Context(), cfg: &v1.ClientCommonConfig{}}
	c.cfg.Transport.TCPMuxKeepaliveInterval = 17
	cfg := c.yamuxConfig()
	require.Equal(t, uint32(512*1024), cfg.InitialStreamWindowSize)
	require.Equal(t, uint32(6*1024*1024), cfg.MaxStreamWindowSize)
	require.Equal(t, 17*time.Second, cfg.KeepAliveInterval)
	require.IsType(t, xlog.LogWriter{}, cfg.LogOutput)
	require.NoError(t, fmux.VerifyConfig(cfg))
}

func TestNewConnector(t *testing.T) {
	for _, protocol := range []string{"quic", "QuIc", "tcp", "kcp", "websocket", "wss", ""} {
		t.Run(protocol, func(t *testing.T) {
			cfg := &v1.ClientCommonConfig{Transport: v1.ClientTransportConfig{Protocol: protocol}}
			c := NewConnector(t.Context(), cfg)
			defer c.Close()
			switch protocol {
			case "quic", "QuIc":
				require.IsType(t, &quicConnector{}, c)
			default:
				require.IsType(t, &defaultConnectorImpl{}, c)
			}
		})
	}
}

func TestConnectorConfigErrors(t *testing.T) {
	for _, protocol := range []string{"tcp", "quic"} {
		t.Run(protocol, func(t *testing.T) {
			cfg := &v1.ClientCommonConfig{ServerAddr: "127.0.0.1"}
			cfg.Transport.Protocol = protocol
			cfg.Transport.TCPMux = new(true)
			cfg.Transport.TLS.Enable = new(true)
			cfg.Transport.TLS.TrustedCaFile = filepath.Join(t.TempDir(), "missing.crt")
			c := NewConnector(t.Context(), cfg)
			defer c.Close()
			err := c.Open()
			require.ErrorContains(t, err, "build tls configuration")
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
	t.Run("proxy url", func(t *testing.T) {
		cfg := &v1.ClientCommonConfig{}
		cfg.Transport.ProxyURL = "http://%zz"
		c := NewConnector(t.Context(), cfg)
		defer c.Close()
		_, err := c.Connect()
		require.ErrorContains(t, err, "parse proxy url")
		var parseErr *url.Error
		require.ErrorAs(t, err, &parseErr)
	})
}

func TestDefaultConnectorTLSConfigCache(t *testing.T) {
	dir := t.TempDir()
	cfg := &v1.ClientCommonConfig{ServerAddr: "example.com"}
	opts := &cfg.Transport.TLS
	opts.Enable = new(true)
	opts.CertFile = filepath.Join(dir, "client.crt")
	opts.KeyFile = filepath.Join(dir, "client.key")
	opts.TrustedCaFile = filepath.Join(dir, "ca.crt")
	writeCerts := func() []byte {
		t.Helper()
		server, err := transport.NewServerTLSConfig("", "", "")
		require.NoError(t, err)
		cert := server.Certificates[0]
		key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
		require.NoError(t, err)
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
		require.NoError(t, os.WriteFile(opts.CertFile, certPEM, 0o600))
		require.NoError(t, os.WriteFile(opts.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600))
		require.NoError(t, os.WriteFile(opts.TrustedCaFile, certPEM, 0o600))
		return cert.Certificate[0]
	}

	original := writeCerts()
	c := NewConnector(t.Context(), cfg).(*defaultConnectorImpl)
	first, err := c.tlsConfig()
	require.NoError(t, err)
	require.Equal(t, cfg.ServerAddr, first.ServerName)
	require.NotNil(t, first.ClientSessionCache)
	require.Equal(t, original, first.Certificates[0].Certificate[0])

	require.NoError(t, os.Remove(opts.TrustedCaFile))
	next := NewConnector(t.Context(), cfg).(*defaultConnectorImpl)
	_, err = next.tlsConfig()
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.Remove(opts.CertFile))
	require.NoError(t, os.Remove(opts.KeyFile))
	cached, err := c.tlsConfig()
	require.NoError(t, err)
	require.Same(t, first, cached)

	replacement := writeCerts()
	reloaded, err := next.tlsConfig()
	require.NoError(t, err)
	require.NotSame(t, first, reloaded)
	require.NotSame(t, first.ClientSessionCache, reloaded.ClientSessionCache)
	require.Equal(t, replacement, reloaded.Certificates[0].Certificate[0])
	require.False(t, first.RootCAs.Equal(reloaded.RootCAs))
}

func newTestTLSConnector(t testing.TB, version uint16) Connector {
	t.Helper()
	server, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	server.MinVersion, server.MaxVersion = version, version
	ln, err := tls.Listen("tcp", "127.0.0.1:0", server)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = conn.Write([]byte{1})
			}()
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	cfg := &v1.ClientCommonConfig{ServerAddr: addr.IP.String(), ServerPort: addr.Port}
	cfg.Transport.Protocol = "tcp"
	cfg.Transport.TCPMux = new(false)
	cfg.Transport.TLS.Complete()
	c := NewConnector(t.Context(), cfg)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Open())
	return c
}

func dialTestTLS(t testing.TB, c Connector) tls.ConnectionState {
	t.Helper()
	conn, err := c.Connect()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	// Read application data so TLS 1.3 processes the post-handshake ticket.
	_, err = io.ReadFull(conn, make([]byte, 1))
	require.NoError(t, err)
	return conn.(*tls.Conn).ConnectionState()
}

func TestDefaultConnectorTLSSessionResumption(t *testing.T) {
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(version), func(t *testing.T) {
			c := newTestTLSConnector(t, version)
			first := dialTestTLS(t, c)
			require.Equal(t, version, first.Version)
			require.False(t, first.DidResume)
			require.True(t, dialTestTLS(t, c).DidResume)
		})
	}
}

func TestDefaultConnectorConcurrentTLS(t *testing.T) {
	c := newTestTLSConnector(t, tls.VersionTLS13)
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			require.True(t, dialTestTLS(t, c).HandshakeComplete)
			require.True(t, dialTestTLS(t, c).DidResume)
		})
	}
}

func TestRealConnectStalledHandshake(t *testing.T) {
	t.Parallel()
	for _, protocol := range []string{"tcp", "websocket"} {
		for _, mode := range []string{"timeout", "cancel"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				t.Parallel()
				ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				require.NoError(t, err)
				defer ln.Close()
				require.NoError(t, ln.SetDeadline(time.Now().Add(3*time.Second)))
				addr := ln.Addr().(*net.TCPAddr)
				cfg := &v1.ClientCommonConfig{ServerAddr: addr.IP.String(), ServerPort: addr.Port}
				cfg.Transport.Protocol = protocol
				if protocol == "tcp" {
					cfg.Transport.TLS.Complete()
				}
				if mode == "timeout" {
					cfg.Transport.DialServerTimeout = 1
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c := &defaultConnectorImpl{ctx: ctx, cfg: cfg}
				result := make(chan error, 1)
				go func() {
					conn, err := c.realConnect()
					if conn != nil {
						conn.Close()
					}
					result <- err
				}()

				// Wait for the TLS ClientHello or HTTP upgrade request, then withhold the response.
				peer, err := ln.Accept()
				require.NoError(t, err)
				defer peer.Close()
				require.NoError(t, peer.SetReadDeadline(time.Now().Add(3*time.Second)))
				_, err = io.ReadFull(peer, make([]byte, 1))
				require.NoError(t, err)
				if mode == "cancel" {
					cancel()
					require.ErrorIs(t, waitConnectorResult(t, result, time.Second), context.Canceled)
					return
				}
				var netErr net.Error
				require.ErrorAs(t, waitConnectorResult(t, result, 3*time.Second), &netErr)
				require.True(t, netErr.Timeout())
			})
		}
	}
}

func TestRealConnectClearsHandshakeDeadline(t *testing.T) {
	t.Parallel()
	server, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	ln, err := tls.Listen("tcp4", "127.0.0.1:0", server)
	require.NoError(t, err)
	ws := netpkg.NewWebsocketListener(ln)
	defer ws.Close()
	addr := ln.Addr().(*net.TCPAddr)
	cfg := &v1.ClientCommonConfig{ServerAddr: addr.IP.String(), ServerPort: addr.Port}
	cfg.Transport.Protocol = "wss"
	cfg.Transport.DialServerTimeout = 1
	c := &defaultConnectorImpl{ctx: t.Context(), cfg: cfg}
	conn, err := c.realConnect()
	require.NoError(t, err)
	defer conn.Close()
	peer, err := ws.Accept()
	require.NoError(t, err)
	defer peer.Close()

	// Exercise both directions after the original handshake deadline has passed.
	time.Sleep(time.Second)
	require.NoError(t, peer.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(peer, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))
	_, err = peer.Write([]byte("pong"))
	require.NoError(t, err)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, "pong", string(buf))
}

func BenchmarkDefaultConnectorTLS(b *testing.B) {
	c := newTestTLSConnector(b, tls.VersionTLS13)
	dialTestTLS(b, c)
	b.ReportAllocs()
	resumed := 0
	for b.Loop() {
		if dialTestTLS(b, c).DidResume {
			resumed++
		}
	}
	b.ReportMetric(float64(resumed)/float64(b.N), "resumed/op")
}

func listenQUICLoopbackUDP(t *testing.T, network string) *net.UDPConn {
	t.Helper()
	ip := net.IPv4(127, 0, 0, 1)
	if network == "udp6" {
		ip = net.IPv6loopback
	}
	socket, err := net.ListenUDP(network, &net.UDPAddr{IP: ip})
	if err != nil && network == "udp6" {
		t.Skipf("cannot bind IPv6 UDP loopback: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = socket.Close() })
	return socket
}

func newQUICListener(t *testing.T, network string, cfg *quic.Config) *quic.Listener {
	t.Helper()
	socket := listenQUICLoopbackUDP(t, network)
	tlsConfig, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	tlsConfig.NextProtos = []string{"frp"}
	listener, err := quic.Listen(socket, tlsConfig, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func quicClientConfig(server net.Addr) *v1.ClientCommonConfig {
	addr := server.(*net.UDPAddr)
	return &v1.ClientCommonConfig{
		ServerAddr: addr.IP.String(),
		ServerPort: addr.Port,
		Transport:  v1.ClientTransportConfig{Protocol: "quic"},
	}
}

func newQUICConnector(t *testing.T, server net.Addr) *quicConnector {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	c := NewConnector(ctx, quicClientConfig(server)).(*quicConnector)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func requireQUICResourcesClosed(t *testing.T, conn *quic.Conn, tr *quic.Transport) {
	t.Helper()
	require.ErrorIs(t, context.Cause(conn.Context()), &quic.ApplicationError{ErrorCode: 0})
	requireQUICTransportClosed(t, tr)
}

func requireQUICTransportClosed(t *testing.T, tr *quic.Transport) {
	t.Helper()
	// An explicit transport close leaves no underlying socket read error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := tr.Dial(ctx, tr.Conn.LocalAddr(), &tls.Config{NextProtos: []string{"frp"}}, nil)
	require.ErrorIs(t, err, quic.ErrTransportClosed)
	require.EqualError(t, err, quic.ErrTransportClosed.Error())
	require.ErrorIs(t, tr.Conn.SetDeadline(time.Time{}), net.ErrClosed)
}

func requireQUICConnectorClosed(t *testing.T, c *quicConnector) {
	t.Helper()
	require.True(t, c.closed)
	require.Empty(t, c.dialCancels)
	require.Nil(t, c.conn)
	require.Nil(t, c.transport)
	require.NoError(t, c.Close())
	require.ErrorIs(t, c.Open(), net.ErrClosed)
	_, err := c.Connect()
	require.ErrorIs(t, err, net.ErrClosed)
}

func requireUDP4PortReleased(t *testing.T, client net.Addr) {
	t.Helper()
	// Rebind the exact wildcard port observed by the peer, even for unpublished dials.
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: client.(*net.UDPAddr).Port})
	require.NoError(t, err)
	require.NoError(t, socket.Close())
}

func waitQUICResult(t *testing.T, result <-chan error) error {
	t.Helper()
	return waitConnectorResult(t, result, time.Second)
}

func waitConnectorResult(t *testing.T, result <-chan error, limit time.Duration) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(limit):
		t.Fatalf("connector operation did not return within %s", limit)
		return nil
	}
}

func TestQUICConnectorOpenAndClose(t *testing.T) {
	for _, tc := range []struct {
		network string
		want    net.IP
	}{
		{"udp4", net.IPv4zero},
		{"udp6", net.IPv6unspecified},
	} {
		t.Run(tc.network, func(t *testing.T) {
			listener := newQUICListener(t, tc.network, nil)
			c := newQUICConnector(t, listener.Addr())
			_, err := c.Connect()
			require.ErrorIs(t, err, net.ErrClosed)
			require.NoError(t, c.Open())
			conn, tr := c.conn, c.transport
			require.NotNil(t, conn)
			require.NotNil(t, tr)
			require.IsType(t, &net.UDPConn{}, tr.Conn)
			local := tr.Conn.LocalAddr().(*net.UDPAddr)
			require.True(t, local.IP.Equal(tc.want), "bound %s, want %s", local.IP, tc.want)
			require.Positive(t, local.Port)

			require.NoError(t, c.Open())
			require.Same(t, conn, c.conn)
			require.Same(t, tr, c.transport)
			require.NoError(t, c.Close())
			requireQUICResourcesClosed(t, conn, tr)
			requireQUICConnectorClosed(t, c)
		})
	}
}

func TestQUICConnectorRedialAfterPeerClose(t *testing.T) {
	for _, operation := range []string{"Open", "publish"} {
		t.Run(operation, func(t *testing.T) {
			listener := newQUICListener(t, "udp4", nil)
			c := newQUICConnector(t, listener.Addr())
			require.NoError(t, c.Open())
			oldConn, oldTr := c.conn, c.transport
			peer, err := listener.Accept(c.ctx)
			require.NoError(t, err)
			require.NoError(t, peer.CloseWithError(42, "restart"))
			select {
			case <-oldConn.Context().Done():
			case <-c.ctx.Done():
				t.Fatal("client did not observe the peer closing the connection")
			}
			require.ErrorIs(t, context.Cause(oldConn.Context()), &quic.ApplicationError{Remote: true, ErrorCode: 42})

			if operation == "Open" {
				require.NoError(t, c.Open())
			} else {
				// A concurrent dial can finish after the cached connection closes.
				conn, tr, err := c.dial(c.ctx)
				require.NoError(t, err)
				require.NoError(t, c.publish(conn, tr))
			}
			require.NotSame(t, oldConn, c.conn)
			require.NotSame(t, oldTr, c.transport)
			requireQUICTransportClosed(t, oldTr)

			peer, err = listener.Accept(c.ctx)
			require.NoError(t, err)
			defer peer.CloseWithError(0, "")
			stream, err := c.Connect()
			require.NoError(t, err)
			_, err = stream.Write([]byte("ping"))
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			incoming, err := peer.AcceptStream(c.ctx)
			require.NoError(t, err)
			require.NoError(t, incoming.SetReadDeadline(time.Now().Add(time.Second)))
			data, err := io.ReadAll(incoming)
			require.NoError(t, err)
			require.Equal(t, "ping", string(data))
		})
	}
}

func TestQUICConnectorInvalidServerPort(t *testing.T) {
	for _, port := range []int{-1, 65536} {
		for _, host := range []string{"unresolved.invalid.", ""} {
			t.Run(net.JoinHostPort(host, strconv.Itoa(port)), func(t *testing.T) {
				c := NewConnector(t.Context(), &v1.ClientCommonConfig{
					ServerAddr: host,
					ServerPort: port,
					Transport:  v1.ClientTransportConfig{Protocol: "quic"},
				}).(*quicConnector)
				defer c.Close()
				c.resolver = &net.Resolver{
					PreferGo: true,
					Dial: func(context.Context, string, string) (net.Conn, error) {
						t.Error("unexpected DNS lookup for invalid port")
						return nil, net.ErrClosed
					},
				}
				c.listenUDP = func(*net.UDPAddr) (*net.UDPConn, error) {
					t.Error("unexpected UDP bind for invalid port")
					return nil, net.ErrClosed
				}
				var addrErr *net.AddrError
				require.ErrorAs(t, c.Open(), &addrErr)
				require.Equal(t, "invalid port", addrErr.Err)
				require.Equal(t, strconv.Itoa(port), addrErr.Addr)
			})
		}
	}
}

// Track child registrations on the parent independently of the connector's map.
type quicDialParent struct {
	context.Context
	children atomic.Int32
}

// Hide the embedded cancellation state so context.WithCancel uses AfterFunc.
func (*quicDialParent) Value(any) any { return nil }

func (p *quicDialParent) AfterFunc(f func()) func() bool {
	p.children.Add(1)
	// A timeout and the deferred cancel can both unregister the same child.
	release := sync.OnceFunc(func() { p.children.Add(-1) })
	stop := context.AfterFunc(p.Context, func() {
		release()
		f()
	})
	return func() bool {
		release()
		return stop()
	}
}

func TestQUICConnectorStalledDial(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"timeout", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			socket := listenQUICLoopbackUDP(t, "udp4")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			parent := &quicDialParent{Context: ctx}
			cfg := quicClientConfig(socket.LocalAddr())
			cfg.Transport.DialServerTimeout = 1
			c := NewConnector(parent, cfg).(*quicConnector)
			defer c.Close()
			result := make(chan error, 1)
			go func() { result <- c.Open() }()

			require.NoError(t, socket.SetReadDeadline(time.Now().Add(2*time.Second)))
			_, _, err := socket.ReadFromUDP(make([]byte, 2048))
			require.NoError(t, err)
			require.Equal(t, int32(1), parent.children.Load())
			if mode == "cancel" {
				cancel()
				require.ErrorIs(t, waitQUICResult(t, result), context.Canceled)
			} else {
				require.ErrorIs(t, waitConnectorResult(t, result, 3*time.Second), context.DeadlineExceeded)
				require.NoError(t, ctx.Err())
			}
			require.Empty(t, c.dialCancels)
			require.Zero(t, parent.children.Load())
			require.Nil(t, c.conn)
			require.Nil(t, c.transport)
		})
	}
}

func TestQUICConnectorDialFailure(t *testing.T) {
	client := make(chan net.Addr, 1)
	var accept atomic.Bool
	listener := newQUICListener(t, "udp4", &quic.Config{
		GetConfigForClient: func(info *quic.ClientInfo) (*quic.Config, error) {
			if accept.Load() {
				return nil, nil
			}
			select {
			case client <- info.RemoteAddr:
			default:
			}
			return nil, errors.New("reject handshake")
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent := &quicDialParent{Context: ctx}
	c := NewConnector(parent, quicClientConfig(listener.Addr())).(*quicConnector)
	require.Same(t, parent, c.ctx)
	require.ErrorIs(t, c.Open(), &quic.TransportError{Remote: true, ErrorCode: quic.ConnectionRefused})
	require.Empty(t, c.dialCancels)
	require.Zero(t, parent.children.Load())
	require.Nil(t, c.conn)
	require.Nil(t, c.transport)
	requireUDP4PortReleased(t, <-client)

	// Retry without closing the connector after the failed attempt.
	accept.Store(true)
	require.NoError(t, c.Open())
	defer c.Close()
	require.Empty(t, c.dialCancels)
	require.Zero(t, parent.children.Load())
	stream, err := c.Connect()
	require.NoError(t, err)
	require.NoError(t, stream.Close())
}

func TestQUICConnectorCloseDuringDNS(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent := &quicDialParent{Context: ctx}
	c := NewConnector(parent, &v1.ClientCommonConfig{
		ServerAddr: "stalled.invalid.",
		ServerPort: 7000,
		Transport:  v1.ClientTransportConfig{Protocol: "quic"},
	}).(*quicConnector)
	started := make(chan struct{}, 1)
	c.resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	c.listenUDP = func(*net.UDPAddr) (*net.UDPConn, error) {
		t.Error("unexpected UDP bind during DNS lookup")
		return nil, net.ErrClosed
	}
	openErr := make(chan error, 1)
	go func() { openErr <- c.Open() }()
	select {
	case <-started:
	case err := <-openErr:
		t.Fatalf("Open returned before DNS stalled: %v", err)
	case <-ctx.Done():
		t.Fatal("DNS lookup did not start")
	}
	require.Equal(t, int32(1), parent.children.Load())

	closeErr := make(chan error, 1)
	go func() { closeErr <- c.Close() }()
	require.NoError(t, waitQUICResult(t, closeErr))
	require.ErrorIs(t, waitQUICResult(t, openErr), context.Canceled)
	require.NoError(t, ctx.Err())
	require.Zero(t, parent.children.Load())
	requireQUICConnectorClosed(t, c)
}

func TestQUICConnectorCanceledBeforeBind(t *testing.T) {
	// LookupIPAddr can return a literal address even when the context is canceled.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := quicClientConfig(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7000})
	c := NewConnector(ctx, cfg).(*quicConnector)
	c.listenUDP = func(*net.UDPAddr) (*net.UDPConn, error) {
		t.Fatal("unexpected UDP bind after cancellation")
		return nil, net.ErrClosed
	}
	require.ErrorIs(t, c.Open(), context.Canceled)
	require.Empty(t, c.dialCancels)
}

func TestQUICConnectorCloseDuringDial(t *testing.T) {
	socket := listenQUICLoopbackUDP(t, "udp4")
	c := newQUICConnector(t, socket.LocalAddr())
	const attempts = 2
	openErr := make(chan error, attempts)
	for range attempts {
		go func() { openErr <- c.Open() }()
	}

	// Wait for distinct client ports so both dials are waiting for the handshake.
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(2*time.Second)))
	clients := make(map[int]*net.UDPAddr, attempts)
	for len(clients) < attempts {
		_, client, err := socket.ReadFromUDP(make([]byte, 2048))
		require.NoError(t, err)
		clients[client.Port] = client
	}
	select {
	case err := <-openErr:
		t.Fatalf("Open returned before Close: %v", err)
	default:
	}

	closeErr := make(chan error, 1)
	go func() { closeErr <- c.Close() }()
	require.NoError(t, waitQUICResult(t, closeErr))
	for range attempts {
		require.ErrorIs(t, waitQUICResult(t, openErr), context.Canceled)
	}
	for _, client := range clients {
		requireUDP4PortReleased(t, client)
	}
	requireQUICConnectorClosed(t, c)
}

func TestQUICConnectorCloseDuringOpen(t *testing.T) {
	listener := newQUICListener(t, "udp4", nil)
	c := newQUICConnector(t, listener.Addr())
	openErr := make(chan error, 1)
	go func() { openErr <- c.Open() }()

	// Race Close against publication as soon as the peer finishes the handshake.
	peer, err := listener.Accept(c.ctx)
	require.NoError(t, err)
	defer peer.CloseWithError(0, "")
	require.NoError(t, c.Close())
	err = waitQUICResult(t, openErr)
	require.Contains(t, []error{nil, context.Canceled, net.ErrClosed}, err)
	requireUDP4PortReleased(t, peer.RemoteAddr())
	requireQUICConnectorClosed(t, c)
}

func TestQUICConnectorLateHandshake(t *testing.T) {
	listener := newQUICListener(t, "udp4", nil)
	// Stop between a successful dial and publication to force both losing cases.
	t.Run("Close wins", func(t *testing.T) {
		c := newQUICConnector(t, listener.Addr())
		conn, tr, err := c.dial(c.ctx)
		require.NoError(t, err)
		require.NoError(t, c.Close())

		require.ErrorIs(t, c.publish(conn, tr), net.ErrClosed)
		requireQUICResourcesClosed(t, conn, tr)
		requireQUICConnectorClosed(t, c)
	})
	t.Run("another Open wins", func(t *testing.T) {
		c := newQUICConnector(t, listener.Addr())
		conn, tr, err := c.dial(c.ctx)
		require.NoError(t, err)
		require.NoError(t, c.Open())
		winner, winnerTransport := c.conn, c.transport

		require.NoError(t, c.publish(conn, tr))
		requireQUICResourcesClosed(t, conn, tr)
		require.Same(t, winner, c.conn)
		require.Same(t, winnerTransport, c.transport)
	})
}

type streamsBlockedTrace chan struct{}

func (tr streamsBlockedTrace) AddProducer() qlogwriter.Recorder { return tr }
func (tr streamsBlockedTrace) Close() error                     { return nil }

func (tr streamsBlockedTrace) RecordEvent(event qlogwriter.Event) {
	packet, ok := event.(qlog.PacketReceived)
	if !ok {
		return
	}
	for _, frame := range packet.Frames {
		if blocked, ok := frame.Frame.(*qlog.StreamsBlockedFrame); ok && blocked.StreamLimit == 1 {
			select {
			case tr <- struct{}{}:
			default:
			}
		}
	}
}

func TestQUICConnectorBlockedStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		timeout int64
		cancel  bool
	}{
		{"timeout", 1, false},
		{"cancel", 0, true},
		{"cancel-before-timeout", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocked := make(streamsBlockedTrace, 1)
			listener := newQUICListener(t, "udp4", &quic.Config{
				MaxIncomingStreams: 1,
				Tracer:             func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace { return blocked },
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			parent := &quicDialParent{Context: ctx}
			cfg := quicClientConfig(listener.Addr())
			cfg.Transport.DialServerTimeout = tc.timeout
			c := NewConnector(parent, cfg).(*quicConnector)
			defer c.Close()
			require.NoError(t, c.Open())
			require.Zero(t, parent.children.Load())
			conn := c.conn
			peer, err := listener.Accept(ctx)
			require.NoError(t, err)
			defer peer.CloseWithError(0, "")
			first, err := c.Connect()
			require.NoError(t, err)
			defer first.Close()
			result := make(chan error, 1)
			go func() {
				_, err := c.Connect()
				result <- err
			}()
			select {
			case <-blocked:
			case err := <-result:
				t.Fatalf("second Connect returned before blocking: %v", err)
			case <-ctx.Done():
				t.Fatal("peer did not receive STREAMS_BLOCKED")
			}
			if tc.cancel {
				cancel()
				require.ErrorIs(t, waitQUICResult(t, result), context.Canceled)
				return
			}
			require.ErrorIs(t, waitConnectorResult(t, result, 3*time.Second), context.DeadlineExceeded)
			require.NoError(t, ctx.Err())
			require.NoError(t, conn.Context().Err())

			// Finish both directions of the first stream to return the peer's credit.
			_, err = first.Write([]byte("ping"))
			require.NoError(t, err)
			incoming, err := peer.AcceptStream(ctx)
			require.NoError(t, err)
			require.NoError(t, incoming.Close())
			require.NoError(t, first.Close())
			require.NoError(t, incoming.SetReadDeadline(time.Now().Add(time.Second)))
			data, err := io.ReadAll(incoming)
			require.NoError(t, err)
			require.Equal(t, "ping", string(data))
			next, err := c.Connect()
			require.NoError(t, err)
			require.NoError(t, next.Close())
			require.Same(t, conn, c.conn)
		})
	}
}

func TestQUICConnectorConcurrentClose(t *testing.T) {
	blocked := make(streamsBlockedTrace, 1)
	listener := newQUICListener(t, "udp4", &quic.Config{
		MaxIncomingStreams: 1,
		Tracer:             func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace { return blocked },
	})
	c := newQUICConnector(t, listener.Addr())
	require.NoError(t, c.Open())
	conn, tr := c.conn, c.transport
	stream, err := c.Connect()
	require.NoError(t, err)
	defer stream.Close()
	connectErr := make(chan error, 1)
	go func() {
		_, err := c.Connect()
		connectErr <- err
	}()

	// The peer must see STREAMS_BLOCKED before Close can race the second Connect.
	select {
	case <-blocked:
	case err := <-connectErr:
		t.Fatalf("second Connect returned before Close: %v", err)
	case <-c.ctx.Done():
		t.Fatal("peer did not receive STREAMS_BLOCKED")
	}
	closeErr := make(chan error, 2)
	for range 2 {
		go func() { closeErr <- c.Close() }()
	}
	require.ErrorIs(t, waitQUICResult(t, connectErr), net.ErrClosed)
	for range 2 {
		require.NoError(t, waitQUICResult(t, closeErr))
	}
	requireQUICResourcesClosed(t, conn, tr)
	requireQUICConnectorClosed(t, c)
}

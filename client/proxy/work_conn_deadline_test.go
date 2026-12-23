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

//go:build !frps

package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/config/types"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	clientplugin "github.com/fatedier/frp/pkg/plugin/client"
	"github.com/fatedier/frp/pkg/util/limit"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
	serverproxy "github.com/fatedier/frp/server/proxy"
)

const workConnTimeout = 5 * time.Second

func newWorkProxy(t *testing.T, plugin v1.TypedClientPluginOptions, transport v1.ProxyTransport) *BaseProxy {
	t.Helper()
	pxy := &BaseProxy{
		ctx:           t.Context(),
		xl:            xlog.New(),
		encryptionKey: []byte("work-conn-test"),
		limiter:       limit.NewBandwidthLimiter(transport.BandwidthLimit.Bytes()),
		baseCfg: &v1.ProxyBaseConfig{
			Transport:    transport,
			ProxyBackend: v1.ProxyBackend{Plugin: plugin},
		},
	}
	require.NoError(t, pxy.Run())
	t.Cleanup(pxy.Close)
	return pxy
}

func forEachWorkTransport(t *testing.T, plugin v1.TypedClientPluginOptions, test func(*testing.T, *BaseProxy)) {
	t.Helper()
	bandwidth, err := types.NewBandwidthQuantity("1MB")
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		transport v1.ProxyTransport
	}{
		{"compression", v1.ProxyTransport{UseCompression: true}},
		{"encryption", v1.ProxyTransport{UseEncryption: true}},
		{"both", v1.ProxyTransport{UseCompression: true, UseEncryption: true}},
		{"both-with-limit", v1.ProxyTransport{UseCompression: true, UseEncryption: true, BandwidthLimit: bandwidth}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test(t, newWorkProxy(t, plugin, tc.transport))
		})
	}
}

// Read StartWorkConn before handing the raw client connection to frpc.
func newWorkConnPair(t *testing.T, pxy *BaseProxy) (net.Conn, net.Conn, *msg.StartWorkConn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer ln.Close()
	client, err := net.DialTimeout("tcp", ln.Addr().String(), workConnTimeout)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	deadline := time.Now().Add(workConnTimeout)
	require.NoError(t, ln.SetDeadline(deadline))
	server, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	require.NoError(t, server.SetDeadline(deadline))
	require.NoError(t, client.SetDeadline(deadline))

	cfg := &v1.HTTPProxyConfig{ProxyBaseConfig: v1.ProxyBaseConfig{
		Name:      "test",
		Type:      string(v1.ProxyTypeHTTP),
		Transport: pxy.baseCfg.Transport,
	}}
	frps, err := serverproxy.NewProxy(t.Context(), &serverproxy.Options{
		Configurer:    cfg,
		EncryptionKey: pxy.encryptionKey,
		GetWorkConnFn: func() (*serverproxy.WorkConn, error) {
			return serverproxy.NewWorkConn(msg.NewConn(server, msg.NewV1ReadWriter(server))), nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(frps.Close)
	peer, err := frps.(*serverproxy.HTTPProxy).GetRealConn("192.0.2.1:1234")
	require.NoError(t, err)
	t.Cleanup(func() { peer.Close() })
	var start msg.StartWorkConn
	require.NoError(t, msg.ReadMsgInto(client, &start))
	return client, peer, &start
}

func TestWorkConnReadDeadlineRecovery(t *testing.T) {
	forEachWorkTransport(t, v1.TypedClientPluginOptions{}, func(t *testing.T, pxy *BaseProxy) {
		raw, peer, _ := newWorkConnPair(t, pxy)
		client, err := pxy.wrapWorkConn(raw, pxy.encryptionBlock)
		require.NoError(t, err)
		t.Cleanup(func() { client.Close() })
		// Bound the test even when both read deadlines have been cleared.
		timer := time.AfterFunc(workConnTimeout, func() { raw.Close() })
		t.Cleanup(func() { timer.Stop() })
		send := func(from, to net.Conn, payload string) {
			t.Helper()
			_, err := io.WriteString(from, payload)
			require.NoError(t, err)
			buf := make([]byte, len(payload))
			_, err = io.ReadFull(to, buf)
			require.NoError(t, err)
			require.Equal(t, payload, string(buf))
		}

		// Initialize both readers before interrupting a read on the live stream.
		send(peer, client, "request")
		send(client, peer, "response")
		for _, conn := range []net.Conn{client, peer} {
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(-time.Second)))
			n, err := conn.Read(make([]byte, 1))
			require.Zero(t, n)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			require.NoError(t, conn.SetReadDeadline(time.Time{}))
		}
		send(peer, client, "next request")
		send(client, peer, "next response")
	})
}

type timeoutObserver struct {
	net.Conn
	timeouts chan struct{}
}

func (c *timeoutObserver) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		select {
		case c.timeouts <- struct{}{}:
		default:
		}
	}
	return n, err
}

// net/http interrupts its background read with a past deadline on request
// completion and hijack. Wait for the actual timeout to avoid pipelining.
func (c *timeoutObserver) waitForTimeout(t *testing.T) {
	t.Helper()
	select {
	case <-c.timeouts:
	case <-time.After(workConnTimeout):
		t.Fatal("net/http did not interrupt the background read")
	}
}

func newHTTPPluginConn(t *testing.T, pxy *BaseProxy) (net.Conn, *timeoutObserver) {
	t.Helper()
	raw, peer, start := newWorkConnPair(t, pxy)
	closed := make(chan struct{})
	observer := &timeoutObserver{
		Conn:     netpkg.WrapCloseNotifyConn(raw, func(error) { close(closed) }),
		timeouts: make(chan struct{}, 1),
	}
	// http_proxy reads the method synchronously before handing off to net/http.
	go pxy.InWorkConn(observer, start)
	conn := peer
	switch pxy.baseCfg.Plugin.Type {
	case v1.PluginHTTPS2HTTP, v1.PluginHTTPS2HTTPS:
		conn = tls.Client(peer, &tls.Config{InsecureSkipVerify: true})
	}
	t.Cleanup(func() {
		conn.Close()
		select {
		case <-closed:
		case <-time.After(workConnTimeout):
			t.Error("plugin did not close its work connection")
		}
	})
	return conn, observer
}

type closeObserverPlugin struct {
	clientplugin.Plugin
	closed chan net.Conn
}

func (p *closeObserverPlugin) Handle(ctx context.Context, info *clientplugin.ConnectionInfo) {
	// Observe completion of the outer Close, after the compression codec is recycled.
	conn := info.Conn
	info.Conn = netpkg.WrapCloseNotifyConn(conn, func(error) { p.closed <- conn })
	p.Plugin.Handle(ctx, info)
}

func TestHTTPSPluginForwardsSourceAndRecyclesConn(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Forwarded-For", r.Header.Get("X-Forwarded-For"))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(backend.Close)
	pxy := newWorkProxy(t, v1.TypedClientPluginOptions{
		Type:                v1.PluginHTTPS2HTTP,
		ClientPluginOptions: &v1.HTTPS2HTTPPluginOptions{LocalAddr: backend.Listener.Addr().String()},
	}, v1.ProxyTransport{UseEncryption: true, UseCompression: true})
	closed := make(chan net.Conn, 1)
	pxy.proxyPlugin = &closeObserverPlugin{Plugin: pxy.proxyPlugin, closed: closed}
	conn, _ := newHTTPPluginConn(t, pxy)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, backend.URL, nil)
	require.NoError(t, err)
	req.Close = true
	require.NoError(t, req.Write(conn))
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, "192.0.2.1", resp.Header.Get("X-Forwarded-For"))

	select {
	case stream := <-closed:
		_, err = stream.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.ErrClosedPipe)
		_, err = stream.Write([]byte("after close"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(workConnTimeout):
		t.Fatal("plugin did not close its compressed connection")
	}
}

func servePluginBackend(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		io.WriteString(w, r.URL.Path)
		return
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: workConnTimeout}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(workConnTimeout))
	ws.SetWriteDeadline(time.Now().Add(workConnTimeout))
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if err := ws.WriteMessage(kind, append([]byte("echo:"), data...)); err != nil {
			return
		}
	}
}

func TestHTTPPluginReadDeadlineRecovery(t *testing.T) {
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		timeout := time.After(workConnTimeout)
		for runtime.NumGoroutine() > before {
			select {
			case <-tick.C:
			case <-timeout:
				t.Fatalf("goroutines after plugin shutdown: %d, before: %d", runtime.NumGoroutine(), before)
			}
		}
	})

	handler := http.HandlerFunc(servePluginBackend)
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	tlsBackend := httptest.NewTLSServer(handler)
	t.Cleanup(tlsBackend.Close)
	addr, tlsAddr := backend.Listener.Addr().String(), tlsBackend.Listener.Addr().String()
	dir := t.TempDir()
	paths := []string{"first.txt", "second.txt"}
	for _, name := range paths {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("/"+name), 0o600))
	}

	for _, plugin := range []v1.TypedClientPluginOptions{
		{Type: v1.PluginHTTP2HTTP, ClientPluginOptions: &v1.HTTP2HTTPPluginOptions{LocalAddr: addr}},
		{Type: v1.PluginHTTP2HTTPS, ClientPluginOptions: &v1.HTTP2HTTPSPluginOptions{LocalAddr: tlsAddr}},
		{Type: v1.PluginHTTPS2HTTP, ClientPluginOptions: &v1.HTTPS2HTTPPluginOptions{LocalAddr: addr}},
		{Type: v1.PluginHTTPS2HTTPS, ClientPluginOptions: &v1.HTTPS2HTTPSPluginOptions{LocalAddr: tlsAddr}},
		{Type: v1.PluginHTTPProxy, ClientPluginOptions: &v1.HTTPProxyPluginOptions{}},
		{Type: v1.PluginStaticFile, ClientPluginOptions: &v1.StaticFilePluginOptions{LocalPath: dir}},
	} {
		t.Run(plugin.Type, func(t *testing.T) {
			forEachWorkTransport(t, plugin, func(t *testing.T, pxy *BaseProxy) {
				t.Run("keep-alive", func(t *testing.T) {
					testPluginKeepAlive(t, pxy, backend.URL, paths)
				})
				// Only the four reverse proxies forward WebSocket upgrades.
				if plugin.Type != v1.PluginHTTPProxy && plugin.Type != v1.PluginStaticFile {
					t.Run("websocket", func(t *testing.T) {
						testPluginWebSocket(t, pxy)
					})
				}
			})
		})
	}
}

func testPluginKeepAlive(t *testing.T, pxy *BaseProxy, baseURL string, paths []string) {
	conn, observer := newHTTPPluginConn(t, pxy)
	reader := bufio.NewReader(conn)
	for _, name := range paths {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/"+name, nil)
		require.NoError(t, err)
		if pxy.baseCfg.Plugin.Type == v1.PluginHTTPProxy {
			require.NoError(t, req.WriteProxy(conn))
		} else {
			require.NoError(t, req.Write(conn))
		}
		resp, err := http.ReadResponse(reader, req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.False(t, resp.Close)
		require.Equal(t, req.URL.Path, string(body))
		observer.waitForTimeout(t)
	}
}

func testPluginWebSocket(t *testing.T, pxy *BaseProxy) {
	conn, observer := newHTTPPluginConn(t, pxy)
	dialer := websocket.Dialer{
		HandshakeTimeout: workConnTimeout,
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return conn, nil
		},
	}
	ws, resp, err := dialer.DialContext(t.Context(), "ws://example.test/socket", nil)
	require.NoError(t, err)
	t.Cleanup(func() { ws.Close() })
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	observer.waitForTimeout(t)
	require.NoError(t, ws.SetWriteDeadline(time.Now().Add(workConnTimeout)))
	require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte("ping")))
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(workConnTimeout)))
	kind, data, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, kind)
	require.Equal(t, "echo:ping", string(data))
	require.NoError(t, ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
	_, _, err = ws.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "WebSocket close: %v", err)
}

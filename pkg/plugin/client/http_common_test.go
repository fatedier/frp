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

package client

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func newTestHTTPBridge(t *testing.T, name, addr string) *httpBridgePlugin {
	t.Helper()
	switch name {
	case v1.PluginHTTP2HTTP:
		p, err := NewHTTP2HTTPPlugin(PluginContext{}, &v1.HTTP2HTTPPluginOptions{LocalAddr: addr})
		require.NoError(t, err)
		return p.(*HTTP2HTTPPlugin).httpBridgePlugin
	case v1.PluginHTTP2HTTPS:
		p, err := NewHTTP2HTTPSPlugin(PluginContext{}, &v1.HTTP2HTTPSPluginOptions{LocalAddr: addr})
		require.NoError(t, err)
		return p.(*HTTP2HTTPSPlugin).httpBridgePlugin
	case v1.PluginHTTPS2HTTP:
		p, err := NewHTTPS2HTTPPlugin(PluginContext{}, &v1.HTTPS2HTTPPluginOptions{LocalAddr: addr})
		require.NoError(t, err)
		return p.(*HTTPS2HTTPPlugin).httpBridgePlugin
	case v1.PluginHTTPS2HTTPS:
		p, err := NewHTTPS2HTTPSPlugin(PluginContext{}, &v1.HTTPS2HTTPSPluginOptions{LocalAddr: addr})
		require.NoError(t, err)
		return p.(*HTTPS2HTTPSPlugin).httpBridgePlugin
	default:
		t.Fatalf("unknown bridge %q", name)
		return nil
	}
}

func TestHTTPBridgeTransports(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport)
	before := base.Clone()
	seen := make(map[*http.Transport]bool)
	for _, tc := range []struct {
		name         string
		httpsBackend bool
	}{
		{v1.PluginHTTP2HTTP, false},
		{v1.PluginHTTP2HTTPS, true},
		{v1.PluginHTTPS2HTTP, false},
		{v1.PluginHTTPS2HTTPS, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states := make(chan http.ConnState, 2)
			backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(r.Proto))
			}))
			backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateIdle || state == http.StateClosed {
					states <- state
				}
			}
			if tc.httpsBackend {
				backend.EnableHTTP2 = true
				backend.StartTLS()
			} else {
				backend.Start()
			}
			defer backend.Close()

			p := newTestHTTPBridge(t, tc.name, backend.Listener.Addr().String())
			defer p.Close()
			require.Equal(t, 120*time.Second, p.s.IdleTimeout)
			tr := p.transport
			require.NotNil(t, tr)
			require.NotSame(t, base, tr)
			require.False(t, seen[tr], "bridge transport was reused")
			seen[tr] = true
			require.Nil(t, tr.Proxy)
			require.NotNil(t, tr.DialContext)
			require.GreaterOrEqual(t, tr.MaxIdleConns, 64)
			require.Equal(t, 64, tr.MaxIdleConnsPerHost)
			require.Equal(t, 90*time.Second, tr.IdleConnTimeout)
			require.Equal(t, tc.httpsBackend, tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify)

			rec := httptest.NewRecorder()
			p.s.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "HTTP/1.1", rec.Body.String())

			expectState := func(want http.ConnState) {
				t.Helper()
				select {
				case state := <-states:
					require.Equal(t, want, state)
				case <-time.After(3 * time.Second):
					t.Fatalf("timed out waiting for backend state %v", want)
				}
			}
			expectState(http.StateIdle)
			require.Empty(t, states)
			require.NoError(t, p.Close())
			expectState(http.StateClosed)
		})
	}

	require.Same(t, base, http.DefaultTransport)
	require.NotNil(t, base.Proxy)
	require.Equal(t, before.MaxIdleConns, base.MaxIdleConns)
	require.Equal(t, before.MaxIdleConnsPerHost, base.MaxIdleConnsPerHost)
	require.Equal(t, before.IdleConnTimeout, base.IdleConnTimeout)
	require.Equal(t, before.ForceAttemptHTTP2, base.ForceAttemptHTTP2)
	require.False(t, base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify)
}

func TestHTTPBridgeKeepsForwardedHeaders(t *testing.T) {
	forwarded := map[string]string{
		"X-Forwarded-For":   "192.0.2.1",
		"X-Forwarded-Host":  "example.com",
		"X-Forwarded-Proto": "http",
	}
	for _, name := range []string{v1.PluginHTTP2HTTP, v1.PluginHTTP2HTTPS} {
		t.Run(name, func(t *testing.T) {
			got := make(chan http.Header, 1)
			backend := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got <- r.Header
			}))
			if name == v1.PluginHTTP2HTTPS {
				backend.StartTLS()
			} else {
				backend.Start()
			}
			defer backend.Close()

			p := newTestHTTPBridge(t, name, backend.Listener.Addr().String())
			defer p.Close()

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for k, v := range forwarded {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			p.s.Handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)

			header := <-got
			for k, v := range forwarded {
				require.Equal(t, []string{v}, header.Values(k), k)
			}
		})
	}
}

func TestHTTPProxyAndStaticFileIdleTimeout(t *testing.T) {
	proxy, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{})
	require.NoError(t, err)
	defer proxy.Close()
	require.Equal(t, 120*time.Second, proxy.(*HTTPProxy).s.IdleTimeout)

	files, err := NewStaticFilePlugin(PluginContext{}, &v1.StaticFilePluginOptions{})
	require.NoError(t, err)
	defer files.Close()
	require.Equal(t, 120*time.Second, files.(*StaticFilePlugin).s.IdleTimeout)
}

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

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
)

func TestHTTPPluginTransport(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport)
	for _, tc := range []struct {
		addr        string
		verify      bool
		seconds     int
		wantTimeout time.Duration
	}{
		{"example.org", false, 0, 30 * time.Second},
		{"http://example.org", true, -1, 30 * time.Second},
		{"https://example.org", true, 9, 9 * time.Second},
		{"https://example.org", false, 2, 2 * time.Second},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			p := NewHTTPPluginOptions(v1.HTTPPluginOptions{
				Addr: tc.addr, Path: "/handler", TLSVerify: tc.verify, TimeoutSeconds: tc.seconds, Ops: []string{OpLogin},
			}).(*httpPlugin)
			require.Equal(t, tc.wantTimeout, p.client.Timeout)
			tr := p.client.Transport.(*http.Transport)
			require.NotSame(t, base, tr)
			require.NotNil(t, tr.DialContext)
			require.NotNil(t, tr.Proxy)
			require.Equal(t, base.TLSHandshakeTimeout, tr.TLSHandshakeTimeout)
			require.Equal(t, base.IdleConnTimeout, tr.IdleConnTimeout)
			require.Equal(t, base.ForceAttemptHTTP2, tr.ForceAttemptHTTP2)
			require.GreaterOrEqual(t, tr.MaxIdleConns, 100)
			require.Equal(t, 100, tr.MaxIdleConnsPerHost)
			if strings.HasPrefix(tc.addr, "https://") {
				require.NotNil(t, tr.TLSClientConfig)
				require.Equal(t, !tc.verify, tr.TLSClientConfig.InsecureSkipVerify)
			} else {
				require.Equal(t, "http://example.org/handler", p.url)
			}
		})
	}
}

func TestHTTPPluginTransportCaseInsensitiveScheme(t *testing.T) {
	for _, tc := range []struct {
		addr    string
		wantURL string
		wantTLS bool
		verify  bool
	}{
		{"HTTPS://example.org", "HTTPS://example.org/handler", true, false},
		{"Http://example.org", "Http://example.org/handler", false, false},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			p := NewHTTPPluginOptions(v1.HTTPPluginOptions{
				Addr: tc.addr, Path: "/handler", TLSVerify: tc.verify, Ops: []string{OpLogin},
			}).(*httpPlugin)
			require.Equal(t, tc.wantURL, p.url)
			tr := p.client.Transport.(*http.Transport)
			if tc.wantTLS {
				require.NotNil(t, tr.TLSClientConfig)
				require.Equal(t, !tc.verify, tr.TLSClientConfig.InsecureSkipVerify)
			} else {
				require.False(t, tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify)
			}
		})
	}
}

func TestHTTPPluginResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unchanged", `{"unchange":true,"content":{"user":"original"}}`},
		{"rewritten", `{"unchange":false,"content":{"user":"rewritten"}}`},
		{"invalid rewrite", `{"unchange":false,"content":{"user":42}}`},
		{"rejected", `{"reject":true,"reject_reason":"blocked","content":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req Request
				if r.Method != http.MethodPost || r.URL.Path != "/handler" ||
					r.URL.Query().Get("op") != OpLogin || r.URL.Query().Get("version") != APIVersion ||
					r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Frp-Reqid") != "trace" ||
					json.NewDecoder(r.Body).Decode(&req) != nil || req.Version != APIVersion || req.Op != OpLogin {
					t.Error("invalid plugin request")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: srv.URL, Path: "/handler", Ops: []string{OpLogin}})
			require.True(t, p.IsSupport(OpLogin))
			require.False(t, p.IsSupport(OpPing))
			res, content, err := p.Handle(NewReqidContext(t.Context(), "trace"), OpLogin, LoginContent{})
			if tc.name == "invalid rewrite" {
				require.ErrorContains(t, err, "cannot unmarshal")
				return
			}
			require.NoError(t, err)
			switch tc.name {
			case "unchanged":
				require.True(t, res.Unchange)
				require.Equal(t, &LoginContent{Login: msg.Login{User: "original"}}, content)
			case "rewritten":
				require.Equal(t, &LoginContent{Login: msg.Login{User: "rewritten"}}, content)
				require.Same(t, content, res.Content)
			case "rejected":
				require.True(t, res.Reject)
				require.Equal(t, "blocked", res.RejectReason)
			}
		})
	}
}

func TestHTTPPluginNullContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"reject":false,"unchange":false,"content":null}`)
	}))
	defer srv.Close()

	for _, tt := range mutablePluginOps {
		t.Run(tt.name, func(t *testing.T) {
			m := NewManager()
			m.Register(NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: srv.URL, Ops: []string{tt.op}}))
			_, err := callMutableWithUser(t.Context(), m, tt.op, "initial")
			require.ErrorContains(t, err, "request to plugin error")
		})
	}
}

func TestHTTPPluginHandleNullContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"reject":false,"unchange":false,"content":null}`)
	}))
	defer srv.Close()

	p := NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: srv.URL})
	for _, tt := range mutablePluginOps {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := p.Handle(t.Context(), tt.op, tt.content)
			require.ErrorContains(t, err, "unchange is false but content is null")
		})
	}
}

func TestHTTPPluginHandleCloseProxyNullContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"reject":false,"reject_reason":"","unchange":false,"content":null}`)
	}))
	defer srv.Close()

	p := NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: srv.URL})
	_, _, err := p.Handle(t.Context(), OpCloseProxy, CloseProxyContent{})
	require.NoError(t, err)
}

func TestHTTPPluginReusesConnectionAfterError(t *testing.T) {
	peers := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		http.Error(w, "try again", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	p := NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: srv.URL})
	for range 2 {
		_, _, err := p.Handle(t.Context(), OpPing, PingContent{})
		require.ErrorContains(t, err, "503")
	}
	require.Equal(t, <-peers, <-peers)
}

type pluginRoundTripper func(*http.Request) (*http.Response, error)

func (f pluginRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHTTPPluginResponseLimits(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		status, size, wantRead int
		wantError              string
	}{
		{"error", 500, 8192, 4096, "500"},
		{"at limit", 200, maxResponseBodySize, maxResponseBodySize, ""},
		{"over limit", 200, maxResponseBodySize + 10, maxResponseBodySize + 1, "exceeds 4194304 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.Repeat([]byte(" "), tc.size)
			copy(buf, `{"unchange":true}`)
			body := bytes.NewReader(buf)
			p := NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: "example.org"}).(*httpPlugin)
			p.client.Transport = pluginRoundTripper(func(req *http.Request) (*http.Response, error) {
				_ = req.Body.Close()
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(body)}, nil
			})
			_, _, err := p.Handle(t.Context(), OpPing, PingContent{})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantRead, tc.size-body.Len())
		})
	}
}

func TestHTTPPluginTimeoutDuringResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	p := NewHTTPPluginOptions(v1.HTTPPluginOptions{Addr: srv.URL, TimeoutSeconds: 1})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := p.Handle(ctx, OpLogin, LoginContent{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, ctx.Err())
}

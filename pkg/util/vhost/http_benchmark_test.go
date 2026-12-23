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

package vhost

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkHTTPReverseProxyInjectAndRewrite(b *testing.B) {
	for _, tc := range []struct {
		name     string
		endpoint string
	}{
		{"without-endpoint", ""},
		{"with-endpoint", "backend-1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
			rc := RouteConfig{Domain: "app.example.com", Location: "/api", RouteByHTTPUser: "alice"}
			if tc.endpoint != "" {
				rc.ChooseEndpointFn = func() (string, error) { return tc.endpoint, nil }
			}
			if err := rp.Register(rc); err != nil {
				b.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
			req.Host = rc.Domain
			req.SetBasicAuth(rc.RouteByHTTPUser, "secret")
			req.Header.Set("Accept", "application/json")
			req.Header.Set("User-Agent", "frp-bench")
			rewrite := rp.proxy.(*httputil.ReverseProxy).Rewrite

			var out *http.Request
			b.ReportAllocs()
			for b.Loop() {
				in := rp.injectRequestInfoToCtx(req)
				// ReverseProxy clones the outbound request before calling Rewrite.
				out = in.Clone(in.Context())
				rewrite(&httputil.ProxyRequest{In: in, Out: out})
			}
			if out.URL.Host == req.Host || out.Context().Value(RouteInfoKey).(*RequestRouteInfo).Endpoint != tc.endpoint {
				b.Fatal("unexpected route")
			}
		})
	}
}

var notFoundPageBenchmarkSink []byte

func BenchmarkGetNotFoundPageContent(b *testing.B) {
	original := NotFoundPagePath
	b.Cleanup(func() { NotFoundPagePath = original })
	for _, tc := range []struct {
		name string
		page []byte
	}{
		{"default", []byte(NotFound)},
		{"custom", bytes.Repeat([]byte("page"), 1024)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			NotFoundPagePath = ""
			if tc.name == "custom" {
				NotFoundPagePath = filepath.Join(b.TempDir(), "404.html")
				if err := os.WriteFile(NotFoundPagePath, tc.page, 0o600); err != nil {
					b.Fatal(err)
				}
			}
			if !bytes.Equal(getNotFoundPageContent(), tc.page) {
				b.Fatal("unexpected page content")
			}

			var page []byte
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.page)))
			for b.Loop() {
				page = getNotFoundPageContent()
			}
			notFoundPageBenchmarkSink = page
		})
	}
}

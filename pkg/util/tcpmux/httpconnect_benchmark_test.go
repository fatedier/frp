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

package tcpmux

import (
	"io"
	"strings"
	"testing"

	httppkg "github.com/fatedier/frp/pkg/util/http"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

var (
	httpConnectHostSink string
	httpConnectInfoSink map[string]string
)

func BenchmarkHTTPConnectTCPMuxer(b *testing.B) {
	const request = "CONNECT app.example.com:443 HTTP/1.1\r\nHost: app.example.com:443\r\n"
	muxer := &HTTPConnectTCPMuxer{passthrough: true}
	for _, tc := range []struct {
		name, header, user, password string
	}{
		{"plain", "", "", ""},
		{"basic-auth", "Proxy-Authorization: " + httppkg.BasicAuth("alice", "test") + "\r\n", "alice", "test"},
	} {
		raw := request + tc.header + "\r\n"
		b.Run("readHTTPConnectRequest/"+tc.name, func(b *testing.B) {
			var src strings.Reader
			var host, user, password string
			var err error
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for b.Loop() {
				src.Reset(raw)
				host, user, password, err = muxer.readHTTPConnectRequest(&src)
				if err != nil {
					b.Fatal(err)
				}
			}
			if host != "app.example.com" || user != tc.user || password != tc.password {
				b.Fatal("unexpected CONNECT request")
			}
			httpConnectHostSink = host
		})

		b.Run("getHostFromHTTPConnect/"+tc.name, func(b *testing.B) {
			var src strings.Reader
			conn := netpkg.WrapReadWriteCloserToConn(struct {
				io.ReadCloser
				io.Writer
			}{io.NopCloser(&src), io.Discard}, nil)
			var info map[string]string
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for b.Loop() {
				src.Reset(raw)
				shared, parsed, err := muxer.getHostFromHTTPConnect(conn)
				if err != nil {
					b.Fatal(err)
				}
				_ = shared.Close()
				info = parsed
			}
			if info["Host"] != "app.example.com" || info["HTTPUser"] != tc.user || info["HTTPPwd"] != tc.password {
				b.Fatal("unexpected CONNECT route info")
			}
			httpConnectInfoSink = info
		})
	}
}

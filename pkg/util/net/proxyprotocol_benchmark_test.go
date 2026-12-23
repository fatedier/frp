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

package net

import (
	"net"
	"testing"
)

var proxyProtocolBenchmarkSink []byte

func BenchmarkBuildProxyProtocolHeader(b *testing.B) {
	for _, tc := range []struct {
		name, src, dst string
	}{
		{"IPv4", "192.0.2.1", "192.0.2.2"},
		{"IPv6", "2001:db8::1", "2001:db8::2"},
	} {
		src := &net.TCPAddr{IP: net.ParseIP(tc.src), Port: 12345}
		dst := &net.TCPAddr{IP: net.ParseIP(tc.dst), Port: 443}
		for _, version := range []string{"v1", "v2"} {
			b.Run(version+"/"+tc.name, func(b *testing.B) {
				var header []byte
				var err error
				b.ReportAllocs()
				for b.Loop() {
					header, err = BuildProxyProtocolHeader(src, dst, version)
					if err != nil {
						b.Fatal(err)
					}
				}
				if len(header) == 0 {
					b.Fatal("empty PROXY protocol header")
				}
				b.SetBytes(int64(len(header)))
				proxyProtocolBenchmarkSink = header
			})
		}
	}
}

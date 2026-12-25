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

package vnet

import (
	"io"
	"net/netip"
	"testing"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func BenchmarkExtractIPAddrs(b *testing.B) {
	for _, tc := range []struct {
		name   string
		packet []byte
	}{
		{"IPv4", ipPacket("10.0.0.1", "10.0.0.2")},
		{"IPv6", ipPacket("2001:db8::1", "2001:db8::2")},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, ok := extractIPAddrs(tc.packet); !ok {
					b.Fatal("valid packet rejected")
				}
			}
		})
	}
}

func BenchmarkServerRouter(b *testing.B) {
	r := newServerRouter()
	b.Cleanup(r.stop)
	sender := r.addConn(libio.WrapReadWriteCloser(nil, io.Discard, nil))
	src := netip.MustParseAddr("2001:db8::1")
	r.registerSrcIP(src, sender)
	b.Run("FindConnBySrc", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got, ok := r.findConnBySrc(src); !ok || got != sender {
				b.Fatal("missing source")
			}
		}
	})
	b.Run("RegisterSrcIP", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			r.registerSrcIP(src, sender)
		}
	})
}

func BenchmarkClientRouterFindConn(b *testing.B) {
	r := newClientRouter()
	b.Cleanup(r.stop)
	routes, err := ParseRoutes([]string{"2001:db8::/64", "10.0.0.0/24"})
	require.NoError(b, err)
	r.addRoute("client", routes, libio.WrapReadWriteCloser(nil, io.Discard, nil))
	dst := netip.MustParseAddr("10.0.0.1")
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := r.findConn(dst); !ok {
			b.Fatal("missing destination")
		}
	}
}

func BenchmarkHandlePacket(b *testing.B) {
	c := NewController(v1.VirtualNetConfig{})
	// Drain the queue inline so every hit measures a successful enqueue.
	sender := &peerSender{queue: make(chan []byte, 1)}
	c.clientRouter.routes["client"] = &routeElement{
		routes: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")},
		sender: sender,
	}
	c.serverRouter.srcIPConns[netip.MustParseAddr("10.0.0.2")] = sender
	for _, tc := range []struct {
		name string
		dst  string
		want bool
	}{
		{"Client", "10.0.0.1", true},
		{"Server", "10.0.0.2", true},
		{"NoRoute", "10.0.0.3", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			packet := ipPacket("10.0.0.4", tc.dst)
			b.ReportAllocs()
			for b.Loop() {
				if sent := c.handlePacket(packet); sent != tc.want {
					b.Fatalf("unexpected enqueue result: %v", sent)
				} else if sent {
					packet = <-sender.queue
				}
			}
		})
	}
}

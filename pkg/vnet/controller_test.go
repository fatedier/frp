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
	"bytes"
	"encoding/base64"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"

	libio "github.com/fatedier/golib/io"
	goliblog "github.com/fatedier/golib/log"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/util/log"
)

func TestReadLoopClientPacketValidation(t *testing.T) {
	for _, level := range []goliblog.Level{log.InfoLevel, log.TraceLevel} {
		t.Run(level.String(), func(t *testing.T) {
			var logs bytes.Buffer
			t.Cleanup(log.SetLogger(level, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
			for _, tc := range []struct {
				name    string
				first   byte
				size    int
				warning string
				forward bool
			}{
				{"short IPv4", 0x45, 19, "parse ipv4 header error: header too short", false},
				{"small IHL", 0x44, 20, "parse ipv4 header error: header too short", false},
				{"truncated options", 0x46, 23, "parse ipv4 header error: extension header too short", false},
				{"short IPv6", 0x60, 39, "parse ipv6 header error: header too short", false},
				{"unknown version", 0x55, 40, "", false},
				{"IPv4", 0x45, 20, "", true},
				{"IPv4 options", 0x46, 24, "", true},
				{"IPv6", 0x60, 40, "", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					logs.Reset()
					packet := make([]byte, tc.size)
					packet[0] = tc.first
					var input, tun bytes.Buffer
					require.NoError(t, WriteMessage(&input, packet))
					c := NewController(v1.VirtualNetConfig{})
					c.tun = libio.WrapReadWriteCloser(nil, &tun, nil)
					c.readLoopClient(t.Context(), libio.WrapReadWriteCloser(&input, io.Discard, nil))

					if tc.forward {
						require.Equal(t, packet, tun.Bytes())
					} else {
						require.Empty(t, tun.Bytes())
					}
					output := logs.String()
					warnings := 1 // The loop ends on EOF.
					if tc.warning != "" {
						require.Contains(t, output, "[W] "+tc.warning+"\n")
						warnings++
					}
					require.Equal(t, warnings, strings.Count(output, "[W] "))
					switch {
					case level == log.InfoLevel:
						require.NotContains(t, output, "[T] ")
					case tc.forward:
						require.Contains(t, output, " >> ")
						require.Contains(t, output, "vnet write to tun (client)")
						require.Contains(t, output, base64.StdEncoding.EncodeToString(packet))
					case tc.warning == "":
						require.Contains(t, output, "unknown packet, discarded(40)")
					}
				})
			}
		})
	}
}

func TestValidIPHeaderLengthMatchesParsers(t *testing.T) {
	var data [60]byte // Largest IPv4 header, including options.
	for size := 1; size <= len(data); size++ {
		for ihl := range 16 {
			data[0] = 0x40 | byte(ihl)
			_, err := ipv4.ParseHeader(data[:size])
			require.Equal(t, err == nil, validIPHeaderLength(data[:size]), "IPv4 size=%d IHL=%d", size, ihl)
		}
		data[0] = 0x60
		_, err := ipv6.ParseHeader(data[:size])
		require.Equal(t, err == nil, validIPHeaderLength(data[:size]), "IPv6 size=%d", size)
	}
}

func BenchmarkValidIPHeaderLength(b *testing.B) {
	for _, tc := range []struct {
		name  string
		first byte
	}{
		{"IPv4", 0x45},
		{"IPv6", 0x60},
	} {
		b.Run(tc.name, func(b *testing.B) {
			packet := make([]byte, maxPacketSize)
			packet[0] = tc.first
			b.ReportAllocs()
			for b.Loop() {
				if !validIPHeaderLength(packet) {
					b.Fatal("valid packet rejected")
				}
			}
		})
	}
}

// TestClientRouterDeleteRouteRequiresMatchingConnection verifies that a stale
// visitor cannot remove a replacement route registered under the same name.
func TestClientRouterDeleteRouteRequiresMatchingConnection(t *testing.T) {
	require := require.New(t)
	controller := NewController(v1.VirtualNetConfig{})

	_, route, err := net.ParseCIDR("10.1.0.1/32")
	require.NoError(err)

	oldConn, oldPeer := net.Pipe()
	t.Cleanup(func() {
		_ = oldConn.Close()
		_ = oldPeer.Close()
	})
	replacementConn, replacementPeer := net.Pipe()
	t.Cleanup(func() {
		_ = replacementConn.Close()
		_ = replacementPeer.Close()
	})

	controller.clientRouter.addRoute("vnet-visitor", []net.IPNet{*route}, oldConn)
	controller.clientRouter.addRoute("vnet-visitor", []net.IPNet{*route}, replacementConn)

	require.False(controller.UnregisterClientRoute("vnet-visitor", oldConn))
	dst := netip.MustParseAddr("10.1.0.1")
	got, ok := controller.clientRouter.findConn(dst)
	require.True(ok)
	require.Same(replacementConn, got.conn)

	// The read loop for an old connection can exit after a replacement route
	// has already been registered. Its deferred cleanup must keep the new owner.
	controller.clientRouter.removeConnRoute(oldConn)
	got, ok = controller.clientRouter.findConn(dst)
	require.True(ok)
	require.Same(replacementConn, got.conn)

	require.True(controller.UnregisterClientRoute("vnet-visitor", replacementConn))
	_, ok = controller.clientRouter.findConn(dst)
	require.False(ok)
}

func ipPacket(src, dst string) []byte {
	from, to := netip.MustParseAddr(src), netip.MustParseAddr(dst)
	if from.Is4() {
		packet := make([]byte, ipv4.HeaderLen)
		packet[0] = 0x45
		copy(packet[12:], from.AsSlice())
		copy(packet[16:], to.AsSlice())
		return packet
	}
	packet := make([]byte, ipv6.HeaderLen)
	packet[0] = 0x60
	copy(packet[8:], from.AsSlice())
	copy(packet[24:], to.AsSlice())
	return packet
}

func TestExtractIPAddrs(t *testing.T) {
	v4 := ipPacket("10.1.2.3", "192.0.2.1")
	for ihl := 5; ihl <= 15; ihl++ {
		packet := make([]byte, ihl*4)
		copy(packet, v4)
		packet[0] = 0x40 | byte(ihl)
		header, err := ipv4.ParseHeader(packet)
		require.NoError(t, err)
		src, dst, ok := extractIPAddrs(packet)
		require.True(t, ok)
		require.Equal(t, header.Src.To4(), net.IP(src.AsSlice()))
		require.Equal(t, header.Dst.To4(), net.IP(dst.AsSlice()))
	}

	v6 := ipPacket("2001:db8::1", "2001:db8:1::2")
	header, err := ipv6.ParseHeader(v6)
	require.NoError(t, err)
	src, dst, ok := extractIPAddrs(v6)
	require.True(t, ok)
	clear(v6)
	require.Equal(t, header.Src, net.IP(src.AsSlice()))
	require.Equal(t, header.Dst, net.IP(dst.AsSlice()))

	for _, data := range [][]byte{nil, v4[:19], {0x60}, make([]byte, 40)} {
		_, _, ok := extractIPAddrs(data)
		require.False(t, ok)
	}
	v6[0] = 0x60
	for _, data := range [][]byte{v4, v6} {
		allocs := testing.AllocsPerRun(100, func() {
			if _, _, ok := extractIPAddrs(data); !ok {
				t.Fatal("valid packet rejected")
			}
		})
		require.Zero(t, allocs)
	}
}

func TestClientRoutePrefixes(t *testing.T) {
	routes, err := ParseRoutes([]string{"10.1.2.3/24", "2001:db8::1/64", "::ffff:192.0.2.0/120"})
	require.NoError(t, err)
	routes = append(routes,
		net.IPNet{IP: net.ParseIP("10.2.3.4"), Mask: net.CIDRMask(32, 32)},
		net.IPNet{IP: net.ParseIP("10.3.4.5"), Mask: net.IPMask{255, 0, 255, 0}},
		net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(24, 32)},
		net.IPNet{IP: net.ParseIP("10.4.5.6"), Mask: net.CIDRMask(64, 128)},
		net.IPNet{IP: net.IP{1}, Mask: net.CIDRMask(0, 32)},
		net.IPNet{},
	)
	r := newClientRouter()
	conn, peer := net.Pipe()
	defer peer.Close()
	defer r.stop()
	r.addRoute("test", routes, conn)
	for _, ip := range []string{"10.1.2.254", "::ffff:10.1.2.9", "10.2.3.4", "192.0.2.1", "2001:db8::f"} {
		sender, ok := r.findConn(netip.MustParseAddr(ip))
		require.True(t, ok, ip)
		require.Same(t, conn, sender.conn)
	}
	for _, ip := range []string{"10.1.3.0", "10.2.3.5", "10.3.4.5", "192.0.3.1", "2001:db8:1::1"} {
		_, ok := r.findConn(netip.MustParseAddr(ip))
		require.False(t, ok, ip)
	}
}

func TestClientRoutesShareSenderUntilLastRemoval(t *testing.T) {
	r := newClientRouter()
	defer r.stop()
	conn, peer := net.Pipe()
	defer peer.Close()
	replacement, other := net.Pipe()
	defer other.Close()
	one, err := ParseRoutes([]string{"10.0.0.1/32"})
	require.NoError(t, err)
	two, err := ParseRoutes([]string{"10.0.0.2/32"})
	require.NoError(t, err)

	require.True(t, r.addRoute("one", one, conn))
	first, ok := r.findConn(netip.MustParseAddr("10.0.0.1"))
	require.True(t, ok)
	require.False(t, r.addRoute("one", one, conn))
	require.False(t, r.addRoute("two", two, conn))
	require.True(t, r.addRoute("one", one, replacement))
	second, ok := r.findConn(netip.MustParseAddr("10.0.0.2"))
	require.True(t, ok)
	require.Same(t, first, second)
	require.False(t, first.closed.Load())
	require.True(t, r.delRoute("two", conn))
	require.True(t, first.closed.Load())
	require.False(t, first.enqueue(nil))
}

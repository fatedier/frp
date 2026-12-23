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
	got, err := controller.clientRouter.findConn(net.ParseIP("10.1.0.1"))
	require.NoError(err)
	require.Same(replacementConn, got)

	// The read loop for an old connection can exit after a replacement route
	// has already been registered. Its deferred cleanup must keep the new owner.
	controller.clientRouter.removeConnRoute(oldConn)
	got, err = controller.clientRouter.findConn(net.ParseIP("10.1.0.1"))
	require.NoError(err)
	require.Same(replacementConn, got)

	require.True(controller.UnregisterClientRoute("vnet-visitor", replacementConn))
	_, err = controller.clientRouter.findConn(net.ParseIP("10.1.0.1"))
	require.Error(err)
}

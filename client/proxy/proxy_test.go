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
	"io"
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
)

func TestHandleTCPWorkConnectionRejectsInvalidAddress(t *testing.T) {
	workConn, peerConn := net.Pipe()
	defer peerConn.Close()

	pxy := &BaseProxy{
		baseCfg: &v1.ProxyBaseConfig{},
		xl:      xlog.New(),
	}
	pxy.HandleTCPWorkConnection(workConn, &msg.StartWorkConn{
		SrcAddr: "[",
		SrcPort: 1,
	}, nil)

	buffer := make([]byte, 1)
	_, err := peerConn.Read(buffer)
	require.ErrorIs(t, err, io.EOF)
}

func TestResolveWorkConnTCPAddr(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1", "2001:db8::1", "::", "::ffff:192.0.2.1"} {
		t.Run(host, func(t *testing.T) {
			want, err := net.ResolveTCPAddr("tcp", net.JoinHostPort(host, "12345"))
			require.NoError(t, err)
			got, err := resolveWorkConnTCPAddr(host, 12345, true)
			require.NoError(t, err)
			require.Equal(t, want, got)

			dst := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
			for _, version := range []string{"v1", "v2"} {
				expected, err := netpkg.BuildProxyProtocolHeader(want, dst, version)
				require.NoError(t, err)
				actual, err := netpkg.BuildProxyProtocolHeader(got, dst, version)
				require.NoError(t, err)
				require.Equal(t, expected, actual)
			}

			allocs := testing.AllocsPerRun(100, func() {
				got, err = resolveWorkConnTCPAddr(host, 12345, false)
			})
			require.NoError(t, err)
			require.Nil(t, got)
			require.Zero(t, allocs)
		})
	}
}

func TestResolveWorkConnTCPAddrFallback(t *testing.T) {
	for _, host := range []string{"fe80::1%lo0", "localhost", "["} {
		want, wantErr := net.ResolveTCPAddr("tcp", net.JoinHostPort(host, "12345"))
		for _, needAddr := range []bool{false, true} {
			got, err := resolveWorkConnTCPAddr(host, 12345, needAddr)
			if wantErr != nil {
				require.EqualError(t, err, wantErr.Error())
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, want, got)
		}
	}
}

func TestHandleTCPWorkConnectionRejectsInvalidDestination(t *testing.T) {
	work, peer := net.Pipe()
	defer peer.Close()
	setPipeDeadline(t, peer)
	pxy := &BaseProxy{baseCfg: &v1.ProxyBaseConfig{}, xl: xlog.New()}
	pxy.HandleTCPWorkConnection(work, &msg.StartWorkConn{
		SrcAddr: "192.0.2.1", SrcPort: 12345,
		DstAddr: "[", DstPort: 1,
	}, nil)

	_, err := peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func BenchmarkResolveWorkConnTCPAddr(b *testing.B) {
	const port = uint16(12345)
	for _, tc := range []struct{ name, host string }{
		{"IPv4", "192.0.2.1"},
		{"IPv6", "2001:db8::1"},
	} {
		b.Run(tc.name+"/ResolveTCPAddr", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = net.ResolveTCPAddr("tcp", net.JoinHostPort(tc.host, strconv.Itoa(int(port))))
			}
		})
		for _, needAddr := range []bool{false, true} {
			b.Run(tc.name+"/needAddr="+strconv.FormatBool(needAddr), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_, _ = resolveWorkConnTCPAddr(tc.host, port, needAddr)
				}
			})
		}
	}
}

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
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/udp"
	"github.com/fatedier/frp/pkg/proto/wire"
	"github.com/fatedier/frp/pkg/util/xlog"
)

func TestUDPProxyInWorkConnGenerationChannels(t *testing.T) {
	cfg := &v1.UDPProxyConfig{ProxyBaseConfig: v1.ProxyBaseConfig{
		Name: "udp", Type: "udp",
		ProxyBackend: v1.ProxyBackend{LocalIP: "127.0.0.1", LocalPort: 9},
	}}
	pxy := NewUDPProxy(&BaseProxy{
		baseCfg: &cfg.ProxyBaseConfig, clientCfg: &v1.ClientCommonConfig{UDPPacketSize: 1500},
		xl: xlog.New(), ctx: context.Background(),
	}, cfg).(*UDPProxy)
	require.NoError(t, pxy.Run())
	defer pxy.Close()

	conn1, peer1 := net.Pipe()
	defer conn1.Close()
	defer peer1.Close()
	conn2, peer2 := net.Pipe()
	defer conn2.Close()
	defer peer2.Close()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	inWorkConn := func(conn net.Conn) {
		defer wg.Done()
		<-start
		pxy.InWorkConn(conn, &msg.StartWorkConn{})
	}
	go inWorkConn(conn1)
	go inWorkConn(conn2)
	close(start)
	wg.Wait()
}

func TestUDPProxyForwarderClose(t *testing.T) {
	for _, tc := range []struct {
		kind, protocol, codec string
	}{
		{"udp", wire.ProtocolV1, ""},
		{"sudp", wire.ProtocolV1, ""},
		{"udp", wire.ProtocolV2, wire.UDPPacketCodecBinary},
		{"sudp", wire.ProtocolV2, wire.UDPPacketCodecBinary},
	} {
		t.Run(tc.kind+"/"+tc.protocol, func(t *testing.T) {
			dst, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer dst.Close()
			base := v1.ProxyBaseConfig{
				Type:         tc.kind,
				ProxyBackend: v1.ProxyBackend{LocalIP: "127.0.0.1", LocalPort: dst.LocalAddr().(*net.UDPAddr).Port},
			}
			var cfg v1.ProxyConfigurer = &v1.UDPProxyConfig{ProxyBaseConfig: base}
			if tc.kind == "sudp" {
				cfg = &v1.SUDPProxyConfig{ProxyBaseConfig: base}
			}
			clientCfg := &v1.ClientCommonConfig{UDPPacketSize: 1500}
			clientCfg.Transport.WireProtocol = tc.protocol
			pxy := NewProxy(t.Context(), cfg, clientCfg, nil, nil, nil, tc.codec)
			require.NoError(t, pxy.Run())
			defer pxy.Close()
			client, server := net.Pipe()
			defer server.Close()
			deadline := time.Now().Add(3 * time.Second)
			require.NoError(t, server.SetDeadline(deadline))
			require.NoError(t, dst.SetDeadline(deadline))
			pxy.InWorkConn(client, &msg.StartWorkConn{})
			peer, err := msg.NewUDPPacketReadWriter(server, tc.protocol, tc.codec)
			require.NoError(t, err)
			req := &msg.UDPPacket{
				Content:    []byte("request"),
				RemoteAddr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234},
			}
			require.NoError(t, peer.WriteMsg(req))
			buf := make([]byte, 64)
			n, src, err := dst.ReadFromUDP(buf)
			require.NoError(t, err)
			require.Equal(t, req.Content, buf[:n])
			_, err = dst.WriteToUDP([]byte("reply"), src)
			require.NoError(t, err)
			var reply msg.UDPPacket
			require.NoError(t, peer.ReadMsgInto(&reply))
			require.Equal(t, "reply", string(reply.Content))
			require.Equal(t, req.RemoteAddr.String(), reply.RemoteAddr.String())

			// Race late replies against teardown while the work connection is not draining.
			var wg sync.WaitGroup
			wg.Go(func() {
				for range 32 {
					_, _ = dst.WriteToUDP([]byte("late"), src)
				}
			})
			wg.Go(pxy.Close)
			wg.Wait()
			_, err = io.Copy(io.Discard, server)
			require.NoError(t, err)
		})
	}
}

func TestUDPProxyBatchAndHeartbeat(t *testing.T) {
	for _, tc := range []struct{ protocol, codec string }{
		{wire.ProtocolV1, ""},
		{wire.ProtocolV2, wire.UDPPacketCodecBinary},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pxy := &BaseProxy{
					xl: xlog.New(), baseCfg: &v1.ProxyBaseConfig{Type: "udp"},
					clientCfg: &v1.ClientCommonConfig{}, udpPacketCodec: tc.codec,
				}
				pxy.clientCfg.Transport.WireProtocol = tc.protocol
				client, peer := net.Pipe()
				defer peer.Close()
				closeCh := make(chan struct{})
				defer close(closeCh)
				start := time.Now()
				_, sendQ := pxy.startUDPPacketIO(client, closeCh)
				require.NotNil(t, sendQ)

				// Block the first write so all three replies queue up together.
				addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
				require.True(t, sendQ.TryPush([]byte("first"), nil, addr))
				synctest.Wait()
				for i := range 3 {
					require.True(t, sendQ.TryPush([]byte{byte(i)}, nil, addr))
				}
				rw, err := msg.NewUDPPacketReadWriter(peer, tc.protocol, tc.codec)
				require.NoError(t, err)
				var first msg.UDPPacket
				require.NoError(t, rw.ReadMsgInto(&first))
				require.Equal(t, "first", string(first.Content))

				// The three queued replies must arrive in one net.Pipe write.
				buf := make([]byte, udp.CoalesceMaxBytes)
				n, err := peer.Read(buf)
				require.NoError(t, err)
				frames := bytes.NewBuffer(buf[:n])
				decoder, err := msg.NewUDPPacketReadWriter(frames, tc.protocol, tc.codec)
				require.NoError(t, err)
				for i := range 3 {
					var pkt msg.UDPPacket
					require.NoError(t, decoder.ReadMsgInto(&pkt))
					require.Equal(t, []byte{byte(i)}, pkt.Content)
					require.Equal(t, addr.String(), pkt.RemoteAddr.String())
				}
				require.Zero(t, frames.Len())
				require.Equal(t, start, time.Now())

				// With no further packets, the first tick must write the ping itself.
				ping, err := rw.ReadMsg()
				require.NoError(t, err)
				require.IsType(t, &msg.Ping{}, ping)
				require.Equal(t, start.Add(30*time.Second), time.Now())
			})
		})
	}
}

func TestUDPProxyHeartbeatRotationClose(t *testing.T) {
	for _, tc := range []struct {
		cfg             v1.ProxyConfigurer
		protocol, codec string
	}{
		{&v1.UDPProxyConfig{}, wire.ProtocolV1, ""},
		{&v1.UDPProxyConfig{}, wire.ProtocolV2, wire.UDPPacketCodecBinary},
		{&v1.SUDPProxyConfig{}, wire.ProtocolV2, wire.UDPPacketCodecBinary},
	} {
		synctest.Test(t, func(t *testing.T) {
			clientCfg := &v1.ClientCommonConfig{UDPPacketSize: 1500}
			clientCfg.Transport.WireProtocol = tc.protocol
			pxy := NewProxy(t.Context(), tc.cfg, clientCfg, nil, nil, nil, tc.codec)
			defer pxy.Close()
			for range 3 {
				client, server := net.Pipe()
				defer server.Close()
				pxy.InWorkConn(client, &msg.StartWorkConn{})
				synctest.Wait()
				time.Sleep(30 * time.Second)
				peer, err := msg.NewUDPPacketReadWriter(server, tc.protocol, tc.codec)
				require.NoError(t, err)
				require.NoError(t, peer.ReadMsgInto(&msg.Ping{}))
				// Leave the next heartbeat blocked during rotation or shutdown.
				time.Sleep(30 * time.Second)
				synctest.Wait()
			}
			pxy.Close()
			synctest.Wait()
		})
	}
}

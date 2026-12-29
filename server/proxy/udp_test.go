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

package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/udp"
	"github.com/fatedier/frp/pkg/proto/wire"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/log"
	frpnet "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
	"github.com/fatedier/frp/server/controller"
	"github.com/fatedier/frp/server/metrics"
	"github.com/fatedier/frp/server/ports"
)

type udpTrafficRecorder struct {
	metrics.ServerMetrics
	in, out, calls atomic.Int64
}

func (r *udpTrafficRecorder) AddTrafficIn(_, _ string, n int64) {
	r.in.Add(n)
	r.calls.Add(1)
}

func (r *udpTrafficRecorder) AddTrafficOut(_, _ string, n int64) {
	r.out.Add(n)
	r.calls.Add(1)
}

func recordUDPTraffic(t testing.TB) *udpTrafficRecorder {
	r := &udpTrafficRecorder{ServerMetrics: metrics.Server}
	metrics.Server = r
	t.Cleanup(func() { metrics.Server = r.ServerMetrics })
	return r
}

func (r *udpTrafficRecorder) check(t *testing.T, in, out, calls int64) {
	t.Helper()
	synctest.Wait()
	require.Equal(t, in, r.in.Load())
	require.Equal(t, out, r.out.Load())
	require.Equal(t, calls, r.calls.Load())
}

func newUDPTestProxy(t *testing.T) (*UDPProxy, *udpTrafficRecorder) {
	r := recordUDPTraffic(t)
	pxy := &UDPProxy{
		BaseProxy: &BaseProxy{
			wireProtocol: wire.ProtocolV2,
			name:         "udp-test",
			configurer:   &v1.UDPProxyConfig{ProxyBaseConfig: v1.ProxyBaseConfig{Type: "udp"}},
			rc:           &controller.ResourceController{UDPPortManager: &ports.Manager{}},
			ctx:          t.Context(),
			xl:           xlog.New(),
		},
		udpConn: &net.UDPConn{},
		sendQ:   udp.NewPacketQueue(1),
		readQ:   udp.NewPacketQueue(0),
	}
	t.Cleanup(func() {
		pxy.Close()
		synctest.Wait()
	})
	return pxy, r
}

func startUDPWorkConn(t *testing.T, pxy *UDPProxy) *msg.Conn {
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close() })
	go pxy.runWorkConn(server)
	return msg.NewConn(client, msg.NewV2ReadWriter(client))
}

func exchangeUDP(t *testing.T, pxy *UDPProxy, peer *msg.Conn, in, out int) {
	t.Helper()
	require.True(t, pxy.sendQ.TryPush(make([]byte, in), nil, nil))
	require.NoError(t, peer.WriteMsg(&msg.UDPPacket{Content: make([]byte, out)}))
	require.NoError(t, peer.ReadMsgInto(&msg.UDPPacket{}))
	pxy.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
}

func TestUDPMetricsThresholdAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pxy, r := newUDPTestProxy(t)
		peer := startUDPWorkConn(t, pxy)
		exchangeUDP(t, pxy, peer, 32768, 33000)
		r.check(t, 0, 0, 0)
		exchangeUDP(t, pxy, peer, 32768, 33000)
		r.check(t, 65536, 66000, 2)
		exchangeUDP(t, pxy, peer, 17, 123)
		pxy.Close()
		r.check(t, 65536+17, 66000+123, 4)
	})
}

func TestUDPMetricsInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := udpMetricsFlushInterval
		udpMetricsFlushInterval = 10 * time.Millisecond
		t.Cleanup(func() { udpMetricsFlushInterval = old })

		pxy, r := newUDPTestProxy(t)
		peer := startUDPWorkConn(t, pxy)
		exchangeUDP(t, pxy, peer, 128, 256)
		// Leave the next WriteMsg blocked on the pipe until the first batch flushes.
		require.True(t, pxy.sendQ.TryPush(make([]byte, 512), nil, nil))
		time.Sleep(udpMetricsFlushInterval - time.Nanosecond)
		r.check(t, 0, 0, 0)
		time.Sleep(time.Nanosecond)
		r.check(t, 128, 256, 2)

		require.NoError(t, peer.ReadMsgInto(&msg.UDPPacket{}))
		exchangeUDP(t, pxy, peer, 64, 32)
		time.Sleep(udpMetricsFlushInterval)
		r.check(t, 128+512+64, 256+32, 4)
		pxy.Close()
		r.check(t, 128+512+64, 256+32, 4)
	})
}

func TestUDPMetricsReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pxy, r := newUDPTestProxy(t)
		peer := startUDPWorkConn(t, pxy)
		exchangeUDP(t, pxy, peer, 101, 77)
		exchangeUDP(t, pxy, peer, 4096, 1024)
		require.NoError(t, peer.Close())
		r.check(t, 4197, 1101, 2)

		peer = startUDPWorkConn(t, pxy)
		exchangeUDP(t, pxy, peer, 40000, 32768)
		exchangeUDP(t, pxy, peer, 30000, 32768)
		r.check(t, 4197+70000, 1101+65536, 4)
		exchangeUDP(t, pxy, peer, 33, 1)

		// Replace a live work connection with a partial batch in both directions.
		peer = startUDPWorkConn(t, pxy)
		r.check(t, 4197+70000+33, 1101+65536+1, 6)
		exchangeUDP(t, pxy, peer, 9, 81)
		pxy.Close()
		r.check(t, 4197+70000+33+9, 1101+65536+1+81, 8)
	})
}

func TestUDPWorkConnBatch(t *testing.T) {
	for _, tc := range []struct{ protocol, codec string }{
		{wire.ProtocolV1, ""},
		{wire.ProtocolV2, ""},
		{wire.ProtocolV2, wire.UDPPacketCodecBinary},
	} {
		t.Run(tc.protocol+"/"+tc.codec, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pxy, r := newUDPTestProxy(t)
				pxy.wireProtocol, pxy.udpPacketCodec = tc.protocol, tc.codec
				pxy.sendQ = udp.NewPacketQueue(2)
				addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
				// Each v1 JSON frame fits its 10 KiB limit even though the combined write exceeds it.
				first, second := bytes.Repeat([]byte{1}, 4096), bytes.Repeat([]byte{2}, 4097)
				require.True(t, pxy.sendQ.TryPush(first, nil, addr))
				require.True(t, pxy.sendQ.TryPush(second, nil, addr))
				peer, server := net.Pipe()
				defer peer.Close()
				go pxy.runWorkConn(server)

				// One net.Pipe Read sees at most one underlying Write.
				buf := make([]byte, udp.CoalesceMaxBytes)
				n, err := peer.Read(buf)
				require.NoError(t, err)
				frames := bytes.NewBuffer(buf[:n])
				rw, err := msg.NewUDPPacketReadWriter(frames, tc.protocol, tc.codec)
				require.NoError(t, err)
				for _, want := range [][]byte{first, second} {
					var pkt msg.UDPPacket
					require.NoError(t, rw.ReadMsgInto(&pkt))
					require.Equal(t, want, pkt.Content)
					require.Equal(t, addr.String(), pkt.RemoteAddr.String())
				}
				require.Zero(t, frames.Len())
				pxy.Close()
				r.check(t, int64(len(first)+len(second)), 0, 1)
			})
		})
	}
}

func TestUDPMetricsBatchFailure(t *testing.T) {
	const large = udp.CoalesceMaxBytes
	for _, tc := range []struct {
		name  string
		sizes []int
		read  int
		want  int64
	}{
		{"failed flush", []int{128, 256}, 0, 0},
		{"failed second flush", []int{8000, 8000, 512, 64}, 2, 16000},
		{"failed bypass", []int{128, large}, 1, 128},
		{"failed after bypass", []int{128, large, 64}, 2, 128 + large},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pxy, r := newUDPTestProxy(t)
				pxy.udpPacketCodec = wire.UDPPacketCodecBinary
				pxy.sendQ = udp.NewPacketQueue(len(tc.sizes))
				addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
				for _, size := range tc.sizes {
					require.True(t, pxy.sendQ.TryPush(make([]byte, size), nil, addr))
				}
				peer, server := net.Pipe()
				defer peer.Close()
				go pxy.runWorkConn(server)
				rw := msg.NewV2BinaryUDPPacketReadWriter(peer)
				for _, size := range tc.sizes[:tc.read] {
					var pkt msg.UDPPacket
					require.NoError(t, rw.ReadMsgInto(&pkt))
					require.Len(t, pkt.Content, size)
				}
				// Prior writes must be visible even while the final write is blocked.
				synctest.Wait()
				time.Sleep(udpMetricsFlushInterval)
				var calls int64
				if tc.want > 0 {
					calls = 1
				}
				r.check(t, tc.want, 0, calls)
				require.NoError(t, peer.Close())
				r.check(t, tc.want, 0, calls)
			})
		})
	}
}

func TestUDPMetricsBatchEncodingError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pxy, r := newUDPTestProxy(t)
		pxy.udpPacketCodec = wire.UDPPacketCodecBinary
		pxy.sendQ = udp.NewPacketQueue(2)
		addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
		require.True(t, pxy.sendQ.TryPush([]byte("unflushed"), nil, addr))
		// A missing remote address is invalid for the binary codec.
		require.True(t, pxy.sendQ.TryPush([]byte("invalid"), nil, nil))
		peer, server := net.Pipe()
		defer peer.Close()
		go pxy.runWorkConn(server)
		n, err := peer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
		require.Zero(t, n)
		r.check(t, 0, 0, 0)
	})
}

func TestUDPWorkConnQUICBlockedWriteOnPeerFIN(t *testing.T) {
	const window = 1024
	serverTLS, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	serverTLS.NextProtos = []string{"frp"}
	listener, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	clientTLS, err := transport.NewClientTLSConfig("", "", "", "")
	require.NoError(t, err)
	clientTLS.NextProtos = serverTLS.NextProtos
	client, err := quic.DialAddr(ctx, listener.Addr().String(), clientTLS, &quic.Config{
		InitialStreamReceiveWindow: window,
		MaxStreamReceiveWindow:     window,
	})
	require.NoError(t, err)
	t.Cleanup(func() { client.CloseWithError(0, "") })
	server, err := listener.Accept(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { server.CloseWithError(0, "") })

	peer, err := client.OpenStreamSync(ctx)
	require.NoError(t, err)
	require.NoError(t, peer.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, msg.NewV2ReadWriter(peer).WriteMsg(&msg.UDPPacket{Content: make([]byte, 256)}))
	stream, err := server.AcceptStream(ctx)
	require.NoError(t, err)
	conn := frpnet.QuicStreamToNetConn(stream, server)

	r := recordUDPTraffic(t)
	pxy := &UDPProxy{
		BaseProxy: &BaseProxy{configurer: &v1.UDPProxyConfig{}, xl: xlog.New(), wireProtocol: wire.ProtocolV2},
		sendQ:     udp.NewPacketQueue(2),
		readQ:     udp.NewPacketQueue(1),
	}
	require.True(t, pxy.sendQ.TryPush(make([]byte, 128), nil, nil))
	done := make(chan struct{})
	go func() {
		pxy.runWorkConn(conn)
		close(done)
	}()
	t.Cleanup(func() {
		conn.SetWriteDeadline(time.Unix(1, 0))
		conn.Close()
		<-done
	})

	// Keep the first packet in its own successful write before blocking the next one.
	_, err = peer.Peek(make([]byte, 128))
	require.NoError(t, err)
	require.True(t, pxy.sendQ.TryPush(make([]byte, 8*window), nil, nil))
	// Wait for a full receive window without consuming data or granting more credit.
	_, err = peer.Peek(make([]byte, window))
	require.NoError(t, err)
	require.NoError(t, peer.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("UDP work connection stalled on a flow-controlled QUIC write after peer FIN")
	}
	require.EqualValues(t, 128, r.in.Load())
	require.EqualValues(t, 256, r.out.Load())
	require.EqualValues(t, 2, r.calls.Load())
}

func TestUDPMetricsConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pxy, r := newUDPTestProxy(t)
		peer := startUDPWorkConn(t, pxy)
		const packets = 257
		go func() {
			for range packets {
				if !pxy.sendQ.TryPush(make([]byte, 1024), nil, nil) {
					t.Error("unexpected packet drop")
					return
				}
				if err := peer.ReadMsgInto(&msg.UDPPacket{}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
		for range packets {
			require.NoError(t, peer.WriteMsg(&msg.UDPPacket{Content: make([]byte, 512)}))
			pxy.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
		}
		synctest.Wait()
		pxy.Close()
		r.check(t, packets*1024, packets*512, 5+3)
	})
}

// Each operation accounts for one packet in each direction, excluding timers, framing and I/O.
func BenchmarkUDPMetrics(b *testing.B) {
	for _, size := range []int64{128, 1024} {
		b.Run(fmt.Sprintf("%dB/direct", size), func(b *testing.B) {
			r := recordUDPTraffic(b)
			b.ReportAllocs()
			b.SetBytes(2 * size)
			for b.Loop() {
				metrics.Server.AddTrafficIn("udp-test", "udp", size)
				metrics.Server.AddTrafficOut("udp-test", "udp", size)
			}
			b.ReportMetric(float64(r.calls.Load())/float64(b.N), "calls/op")
		})
		b.Run(fmt.Sprintf("%dB/batched", size), func(b *testing.B) {
			r := recordUDPTraffic(b)
			b.ReportAllocs()
			b.SetBytes(2 * size)
			var pendingIn, pendingOut atomic.Int64
			for b.Loop() {
				if pendingIn.Add(size) >= udpMetricsFlushBytes {
					metrics.Server.AddTrafficIn("udp-test", "udp", pendingIn.Swap(0))
				}
				if pendingOut.Add(size) >= udpMetricsFlushBytes {
					metrics.Server.AddTrafficOut("udp-test", "udp", pendingOut.Swap(0))
				}
			}
			if n := pendingIn.Swap(0); n > 0 {
				metrics.Server.AddTrafficIn("udp-test", "udp", n)
			}
			if n := pendingOut.Swap(0); n > 0 {
				metrics.Server.AddTrafficOut("udp-test", "udp", n)
			}
			require.Equal(b, int64(b.N)*size, r.in.Load())
			require.Equal(b, int64(b.N)*size, r.out.Load())
			b.ReportMetric(float64(r.calls.Load())/float64(b.N), "calls/op")
		})
	}
}

type udpDeadlineConn struct {
	net.Conn
	deadlines []time.Time
}

func (c *udpDeadlineConn) SetReadDeadline(d time.Time) error {
	c.deadlines = append(c.deadlines, d)
	return c.Conn.SetReadDeadline(d)
}

func TestUDPWorkConnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pxy, _ := newUDPTestProxy(t)
		for _, compressed := range []bool{false, true} {
			client, server := net.Pipe()
			record := &udpDeadlineConn{Conn: server}
			server = record
			if compressed {
				client = frpnet.WithCompressionConn(client)
				server = frpnet.WithCompressionConn(server)
			}
			peer := msg.NewConn(client, msg.NewV2ReadWriter(client))
			done := make(chan struct{})
			start := time.Now()
			go func() {
				pxy.runWorkConn(server)
				close(done)
			}()
			synctest.Wait()
			require.Equal(t, []time.Time{start.Add(time.Minute)}, record.deadlines)
			time.Sleep(9 * time.Second)
			require.NoError(t, peer.WriteMsg(&msg.Ping{}))
			require.NoError(t, peer.WriteMsg(&msg.UDPPacket{}))
			pxy.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
			synctest.Wait()
			require.Len(t, record.deadlines, 1)

			// Pings alone keep the connection alive beyond the initial deadline.
			for i := 1; i <= 7; i++ {
				time.Sleep(time.Until(start.Add(time.Duration(i) * 10 * time.Second)))
				require.NoError(t, peer.WriteMsg(&msg.Ping{}))
				synctest.Wait()
				require.Len(t, record.deadlines, 1+i)
				require.Equal(t, time.Now().Add(time.Minute), record.deadlines[i])
			}
			time.Sleep(11 * time.Second)
			require.NoError(t, peer.WriteMsg(&msg.UDPPacket{}))
			pxy.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
			synctest.Wait()
			require.Len(t, record.deadlines, 9)
			require.Equal(t, time.Now().Add(time.Minute), record.deadlines[8])
			require.NoError(t, peer.Close())
			<-done
		}
	})
}

func TestUDPWorkConnRotationClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pxy, r := newUDPTestProxy(t)
		var wg sync.WaitGroup
		start := func() *msg.Conn {
			client, server := net.Pipe()
			wg.Go(func() { pxy.runWorkConn(server) })
			return msg.NewConn(client, msg.NewV2ReadWriter(client))
		}
		// Block both directions on every generation, including a full read queue.
		for range 8 {
			peer := start()
			synctest.Wait()
			require.True(t, pxy.sendQ.TryPush([]byte("blocked"), nil, nil))
			require.NoError(t, peer.WriteMsg(&msg.UDPPacket{Content: []byte("aborted")}))
			synctest.Wait()
		}
		for range 16 {
			peer := start()
			wg.Go(func() {
				defer peer.Close()
				_ = peer.WriteMsg(&msg.UDPPacket{Content: []byte("aborted")})
			})
			wg.Go(pxy.Close)
		}
		wg.Wait()
		// A decoded packet blocked on the queue never reached the listener.
		r.check(t, 0, 0, 0)
	})
}

func BenchmarkUDPWorkConnReader(b *testing.B) {
	b.Cleanup(log.SetLogger(log.ErrorLevel))
	for _, codec := range []string{"", wire.UDPPacketCodecBinary} {
		name := "json"
		if codec != "" {
			name = "binary"
		}
		b.Run(name, func(b *testing.B) {
			pxy := &UDPProxy{
				BaseProxy: &BaseProxy{
					configurer: &v1.UDPProxyConfig{}, xl: xlog.New(),
					wireProtocol: wire.ProtocolV2, udpPacketCodec: codec,
				},
				readQ: udp.NewPacketQueue(1),
				sendQ: udp.NewPacketQueue(1),
			}
			client, server := net.Pipe()
			record := &udpDeadlineConn{Conn: server}
			done := make(chan struct{})
			go func() {
				pxy.runWorkConn(record)
				close(done)
			}()
			// Pre-encode one frame to measure the reader and queue handoff.
			var frame bytes.Buffer
			writer, err := msg.NewUDPPacketReadWriter(&frame, wire.ProtocolV2, codec)
			require.NoError(b, err)
			packet := &msg.UDPPacket{Content: make([]byte, 64), RemoteAddr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}}
			require.NoError(b, writer.WriteMsg(packet))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := client.Write(frame.Bytes()); err != nil {
					b.Fatal(err)
				}
				pxy.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
			}
			client.Close()
			<-done
			b.ReportMetric(float64(len(record.deadlines))/float64(b.N), "deadlines/op")
		})
	}
}

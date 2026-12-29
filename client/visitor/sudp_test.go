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

package visitor

import (
	"bytes"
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
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

type sudpTestHelper struct {
	Helper
	connect func() (*msg.Conn, error)
	codec   string
}

func (h *sudpTestHelper) ConnectServer() (*msg.Conn, error) { return h.connect() }
func (h *sudpTestHelper) UDPPacketCodec() string            { return h.codec }
func (*sudpTestHelper) RunID() string                       { return "sudp-test" }

func newSUDPTestVisitor(t testing.TB, helper Helper) *SUDPVisitor {
	t.Helper()
	clientCfg := &v1.ClientCommonConfig{UDPPacketSize: 1500}
	clientCfg.Transport.WireProtocol = wire.ProtocolV2
	cfg := &v1.SUDPVisitorConfig{}
	cfg.BindAddr = "127.0.0.1"
	v, err := NewVisitor(t.Context(), cfg, clientCfg, helper)
	require.NoError(t, err)
	sv := v.(*SUDPVisitor)
	sv.sendQ = udp.NewPacketQueue(1)
	sv.readQ = udp.NewPacketQueue(0)
	t.Cleanup(sv.Close)
	return sv
}

type sudpDeadlineConn struct {
	net.Conn
	deadlines []time.Time
}

func (c *sudpDeadlineConn) SetReadDeadline(d time.Time) error {
	c.deadlines = append(c.deadlines, d)
	return c.Conn.SetReadDeadline(d)
}

func TestSUDPWorkerFirstPacketAndBatch(t *testing.T) {
	for _, tc := range []struct{ protocol, codec string }{
		{wire.ProtocolV1, ""},
		{wire.ProtocolV2, wire.UDPPacketCodecBinary},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sv := newSUDPTestVisitor(t, &sudpTestHelper{codec: tc.codec})
				sv.clientCfg.Transport.WireProtocol = tc.protocol
				sv.sendQ = udp.NewPacketQueue(2)
				addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
				first := &msg.UDPPacket{Content: []byte("first"), RemoteAddr: addr}
				require.True(t, sv.sendQ.TryPush([]byte("second"), nil, addr))
				require.True(t, sv.sendQ.TryPush([]byte("third"), nil, addr))
				client, peer := net.Pipe()
				defer peer.Close()
				start := time.Now()
				go sv.worker(client, first)

				// Each net.Pipe read captures a single write, even with the queue prefilled.
				buf := make([]byte, udp.CoalesceMaxBytes)
				for _, want := range [][]string{{"first"}, {"second", "third"}} {
					n, err := peer.Read(buf)
					require.NoError(t, err)
					frames := bytes.NewBuffer(buf[:n])
					rw, err := msg.NewUDPPacketReadWriter(frames, tc.protocol, tc.codec)
					require.NoError(t, err)
					for _, content := range want {
						var pkt msg.UDPPacket
						require.NoError(t, rw.ReadMsgInto(&pkt))
						require.Equal(t, content, string(pkt.Content))
						require.Equal(t, addr.String(), pkt.RemoteAddr.String())
					}
					require.Zero(t, frames.Len())
				}
				require.Equal(t, start, time.Now())
			})
		})
	}
}

func TestSUDPWorkerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sv := newSUDPTestVisitor(t, nil)
		for _, compressed := range []bool{false, true} {
			client, server := net.Pipe()
			record := &sudpDeadlineConn{Conn: client}
			client = record
			if compressed {
				client = netpkg.WithCompressionConn(client)
				server = netpkg.WithCompressionConn(server)
			}
			peer := msg.NewConn(server, msg.NewV2ReadWriter(server))
			done := make(chan struct{})
			start := time.Now()
			go func() {
				sv.worker(client, nil)
				close(done)
			}()
			synctest.Wait()
			require.Equal(t, []time.Time{start.Add(time.Minute)}, record.deadlines)
			time.Sleep(9 * time.Second)
			require.NoError(t, peer.WriteMsg(&msg.Ping{}))
			require.NoError(t, peer.WriteMsg(&msg.UDPPacket{}))
			sv.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
			synctest.Wait()
			require.Len(t, record.deadlines, 1)
			for i := 1; i <= 7; i++ {
				time.Sleep(time.Until(start.Add(time.Duration(i) * 10 * time.Second)))
				require.NoError(t, peer.WriteMsg(&msg.Ping{}))
				synctest.Wait()
				require.Len(t, record.deadlines, 1+i)
				require.Equal(t, time.Now().Add(time.Minute), record.deadlines[i])
			}
			time.Sleep(11 * time.Second)
			require.NoError(t, peer.WriteMsg(&msg.UDPPacket{}))
			sv.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
			synctest.Wait()
			require.Len(t, record.deadlines, 9)
			require.Equal(t, time.Now().Add(time.Minute), record.deadlines[8])
			require.NoError(t, peer.Close())
			<-done
		}
	})
}

func TestSUDPDispatcherBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := make(chan time.Time, 1)
		n := 0
		helper := &sudpTestHelper{connect: func() (*msg.Conn, error) {
			attempts <- time.Now()
			n++
			if n != 7 {
				return nil, net.ErrClosed
			}
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				peer := msg.NewV2ReadWriter(server)
				if err := peer.ReadMsgInto(&msg.NewVisitorConn{}); err != nil {
					t.Error(err)
					return
				}
				if err := peer.WriteMsg(&msg.NewVisitorConnResp{}); err != nil {
					t.Error(err)
					return
				}
				var pkt msg.UDPPacket
				if err := peer.ReadMsgInto(&pkt); err != nil {
					t.Error(err)
				} else if !bytes.Equal(pkt.Content, []byte{7}) {
					t.Errorf("unexpected first packet: %v", pkt.Content)
				}
			}()
			return msg.NewConn(client, msg.NewV2ReadWriter(client)), nil
		}}
		sv := newSUDPTestVisitor(t, helper)
		done := make(chan struct{})
		go func() {
			sv.dispatcher()
			close(done)
		}()
		// The seventh dial succeeds and the peer disconnects after the first packet.
		for i, seconds := range []int{0, 1, 2, 4, 8, 10, 10, 0, 1} {
			start := time.Now()
			var slot *msg.UDPPacket
			ok, err := sv.sendQ.Enqueue(nil, func(dst *msg.UDPPacket) (bool, error) {
				slot = dst
				dst.Content = []byte{byte(i + 1)}
				return true, nil
			})
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, time.Duration(seconds)*time.Second, (<-attempts).Sub(start))
			synctest.Wait()
			// Inspect only while the dispatcher is asleep and no producer can reuse the slot.
			require.Zero(t, *slot)
		}
		start := time.Now()
		sv.Close()
		<-done
		require.Equal(t, start, time.Now())
	})
}

func TestSUDPWorkerConcurrentClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sv := newSUDPTestVisitor(t, nil)
		client, server := net.Pipe()
		defer server.Close()
		var wg sync.WaitGroup
		wg.Go(func() { sv.worker(client, &msg.UDPPacket{}) })
		// Leave the first write blocked and the reader blocked on the read queue.
		require.NoError(t, msg.NewV2ReadWriter(server).WriteMsg(&msg.UDPPacket{}))
		synctest.Wait()
		start := time.Now()
		for range 16 {
			wg.Go(sv.Close)
		}
		wg.Wait()
		require.Equal(t, start, time.Now())
	})
}

func TestSUDPVisitorConcurrentClose(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	sv := newSUDPTestVisitor(t, &sudpTestHelper{connect: func() (*msg.Conn, error) {
		return msg.NewConn(client, msg.NewV2ReadWriter(client)), nil
	}})
	require.NoError(t, sv.Run())
	user, err := net.DialUDP("udp", nil, sv.udpConn.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer user.Close()
	deadline := time.Now().Add(3 * time.Second)
	require.NoError(t, user.SetDeadline(deadline))
	require.NoError(t, server.SetDeadline(deadline))
	_, err = user.Write([]byte("hello"))
	require.NoError(t, err)
	peer := msg.NewV2ReadWriter(server)
	require.NoError(t, peer.ReadMsgInto(&msg.NewVisitorConn{}))
	require.NoError(t, peer.WriteMsg(&msg.NewVisitorConnResp{}))
	var packet msg.UDPPacket
	require.NoError(t, peer.ReadMsgInto(&packet))
	require.NoError(t, peer.WriteMsg(&packet))
	buf := make([]byte, 64)
	n, err := user.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "hello", string(buf[:n]))

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 64 {
			if _, err := user.Write(packet.Content); err != nil {
				return
			}
		}
	})
	wg.Go(func() {
		for range 64 {
			if err := peer.WriteMsg(&packet); err != nil {
				return
			}
		}
	})
	for range 8 {
		wg.Go(sv.Close)
	}
	wg.Wait()
	_, err = io.Copy(io.Discard, server)
	require.NoError(t, err)
}

func BenchmarkSUDPWorkerReader(b *testing.B) {
	b.Cleanup(log.SetLogger(log.ErrorLevel))
	for _, codec := range []string{"", wire.UDPPacketCodecBinary} {
		name := "json"
		if codec != "" {
			name = "binary"
		}
		b.Run(name, func(b *testing.B) {
			sv := newSUDPTestVisitor(b, &sudpTestHelper{codec: codec})
			client, server := net.Pipe()
			record := &sudpDeadlineConn{Conn: client}
			done := make(chan struct{})
			go func() {
				sv.worker(record, nil)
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
				if _, err := server.Write(frame.Bytes()); err != nil {
					b.Fatal(err)
				}
				sv.readQ.Consume(nil, func(*msg.UDPPacket) error { return nil })
			}
			server.Close()
			<-done
			b.ReportMetric(float64(len(record.deadlines))/float64(b.N), "deadlines/op")
		})
	}
}

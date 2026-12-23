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
	"github.com/fatedier/frp/pkg/proto/wire"
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

type sudpTestHelper struct {
	Helper
	connect func() (*msg.Conn, error)
}

func (h *sudpTestHelper) ConnectServer() (*msg.Conn, error) { return h.connect() }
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
	sv.sendCh = make(chan *msg.UDPPacket)
	sv.readCh = make(chan *msg.UDPPacket)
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
			<-sv.readCh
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
			<-sv.readCh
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
				if err := peer.ReadMsgInto(&msg.UDPPacket{}); err != nil {
					t.Error(err)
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
		for _, seconds := range []int{0, 1, 2, 4, 8, 10, 10, 0, 1} {
			start := time.Now()
			sv.sendCh <- &msg.UDPPacket{}
			require.Equal(t, time.Duration(seconds)*time.Second, (<-attempts).Sub(start))
			synctest.Wait()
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
		// Leave the first write blocked and the reader waiting to send to readCh.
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
	sv := newSUDPTestVisitor(b, nil)
	client, server := net.Pipe()
	record := &sudpDeadlineConn{Conn: client}
	done := make(chan struct{})
	go func() {
		sv.worker(record, nil)
		close(done)
	}()
	// Pre-encode one frame so the timed loop measures the reader and channel handoff.
	var frame bytes.Buffer
	require.NoError(b, msg.NewV2ReadWriter(&frame).WriteMsg(&msg.UDPPacket{Content: make([]byte, 64)}))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := server.Write(frame.Bytes()); err != nil {
			b.Fatal(err)
		}
		<-sv.readCh
	}
	server.Close()
	<-done
	b.ReportMetric(float64(len(record.deadlines))/float64(b.N), "deadlines/op")
}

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
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	libio "github.com/fatedier/golib/io"
	"github.com/fatedier/golib/pool"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

const peerTimeout = 3 * time.Second

func checkGoroutines(t *testing.T) {
	t.Helper()
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		synctest.Wait()
		deadline := time.Now().Add(peerTimeout)
		for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		require.LessOrEqual(t, runtime.NumGoroutine(), before, "peer goroutines did not exit")
	})
}

func testPipe(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		peer.Close()
	})
	require.NoError(t, peer.SetDeadline(time.Now().Add(peerTimeout)))
	return conn, peer
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(peerTimeout):
		t.Fatal("timed out waiting for shutdown")
	}
}

func runController(t *testing.T) (*Controller, net.Conn) {
	t.Helper()
	checkGoroutines(t)
	c := NewController(v1.VirtualNetConfig{})
	tun, peer := testPipe(t)
	c.tun = tun
	result := make(chan error, 1)
	go func() { result <- c.Run() }()
	t.Cleanup(func() {
		require.NoError(t, c.Stop())
		select {
		case err := <-result:
			require.ErrorIs(t, err, io.ErrClosedPipe)
		case <-time.After(peerTimeout):
			t.Fatal("Run did not return after Stop")
		}
	})
	return c, peer
}

func TestControllerBlockedPeerAndFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, tun := runController(t)
		slow, slowPeer := testPipe(t)
		fast, fastPeer := testPipe(t)
		for ip, conn := range map[string]net.Conn{"10.0.0.1": slow, "10.0.0.2": fast} {
			routes, err := ParseRoutes([]string{ip + "/32"})
			require.NoError(t, err)
			c.RegisterClientRoute(t.Context(), ip, routes, conn)
		}
		sender, ok := c.clientRouter.findConn(netip.MustParseAddr("10.0.0.1"))
		require.True(t, ok)

		// Reading just the prefix leaves the first write blocked in net.Pipe.
		packet := ipPacket("10.0.0.3", "10.0.0.1")
		_, err := tun.Write(packet)
		require.NoError(t, err)
		var header [4]byte
		_, err = io.ReadFull(slowPeer, header[:])
		require.NoError(t, err)
		require.Equal(t, uint32(len(packet)), binary.LittleEndian.Uint32(header[:]))

		// The first sendQueueSize packets must keep their own bytes. Drop the rest.
		for i := 1; i <= sendQueueSize+16; i++ {
			binary.BigEndian.PutUint16(packet[4:6], uint16(i))
			_, err := tun.Write(packet)
			require.NoError(t, err)
		}
		healthy := ipPacket("10.0.0.3", "10.0.0.2")
		_, err = tun.Write(healthy)
		require.NoError(t, err)
		got, err := ReadMessage(fastPeer)
		require.NoError(t, err)
		require.Equal(t, healthy, got)
		require.Len(t, sender.queue, sendQueueSize)

		first := make([]byte, len(packet))
		_, err = io.ReadFull(slowPeer, first)
		require.NoError(t, err)
		require.Equal(t, ipPacket("10.0.0.3", "10.0.0.1"), first)
		for i := 1; i <= sendQueueSize; i++ {
			got, err := ReadMessage(slowPeer)
			require.NoError(t, err)
			binary.BigEndian.PutUint16(packet[4:6], uint16(i))
			require.Equal(t, packet, got)
		}

		// Stop with a blocked write and a nonempty queue.
		_, err = tun.Write(packet)
		require.NoError(t, err)
		_, err = io.ReadFull(slowPeer, header[:])
		require.NoError(t, err)
		for range 4 {
			_, err := tun.Write(packet)
			require.NoError(t, err)
		}
		require.NoError(t, c.Stop())
		require.NoError(t, c.Stop())
		synctest.Wait()
		require.Empty(t, sender.queue)
		require.False(t, sender.enqueue(nil))
		_, err = slowPeer.Read(first)
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestClientRouteReplacementAndReadLoopExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, tun := runController(t)
		old, oldPeer := testPipe(t)
		next, nextPeer := testPipe(t)
		routes, err := ParseRoutes([]string{"10.0.0.1/32"})
		require.NoError(t, err)
		dst := netip.MustParseAddr("10.0.0.1")
		c.RegisterClientRoute(t.Context(), "client", routes, old)
		first, ok := c.clientRouter.findConn(dst)
		require.True(t, ok)

		packet := ipPacket("10.0.0.2", "10.0.0.1")
		_, err = tun.Write(packet)
		require.NoError(t, err)
		var header [4]byte
		_, err = io.ReadFull(oldPeer, header[:])
		require.NoError(t, err)
		c.RegisterClientRoute(t.Context(), "client", routes, next)
		require.True(t, first.closed.Load())
		_, err = oldPeer.Read(header[:])
		require.ErrorIs(t, err, io.EOF)
		second, ok := c.clientRouter.findConn(dst)
		require.True(t, ok)
		require.Same(t, next, second.conn)

		require.NoError(t, nextPeer.Close())
		synctest.Wait()
		_, found := c.clientRouter.findConn(dst)
		require.False(t, found)
		require.True(t, second.closed.Load())
	})
}

func TestServerPeerSharingAndIPTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, tun := runController(t)
		a, peerA := testPipe(t)
		b, peerB := testPipe(t)
		closedA, closedB := make(chan struct{}), make(chan struct{})
		c.StartServerConnReadLoop(t.Context(), a, func() { close(closedA) })
		c.StartServerConnReadLoop(t.Context(), b, func() { close(closedB) })

		learn := func(peer net.Conn, src, dst string) *peerSender {
			t.Helper()
			packet := ipPacket(src, dst)
			require.NoError(t, WriteMessage(peer, packet))
			buf := make([]byte, maxPacketSize)
			n, err := tun.Read(buf)
			require.NoError(t, err)
			require.Equal(t, packet, buf[:n])
			sender, ok := c.serverRouter.findConnBySrc(netip.MustParseAddr(src))
			require.True(t, ok)
			return sender
		}
		// A malformed packet must neither reach the TUN nor register its source.
		bad := ipPacket("10.0.0.9", "10.0.0.2")
		bad[0] = 0x46
		require.NoError(t, WriteMessage(peerA, bad))
		first := learn(peerA, "10.0.0.1", "10.0.0.2")
		_, ok := c.serverRouter.findConnBySrc(netip.MustParseAddr("10.0.0.9"))
		require.False(t, ok)
		// Peer A must survive even when its only address changes hands.
		second := learn(peerB, "10.0.0.1", "10.0.0.2")
		require.NotSame(t, first, second)
		require.False(t, first.closed.Load())
		require.Same(t, first, learn(peerA, "10.0.0.1", "10.0.0.2"))
		require.Same(t, first, learn(peerA, "2001:db8::1", "2001:db8::2"))
		require.Same(t, first, learn(peerA, "10.0.0.3", "10.0.0.2"))
		require.Same(t, second, learn(peerB, "10.0.0.1", "10.0.0.2"))
		require.False(t, first.closed.Load())

		for peer, packet := range map[net.Conn][]byte{
			peerA: ipPacket("2001:db8::2", "2001:db8::1"),
			peerB: ipPacket("10.0.0.2", "10.0.0.1"),
		} {
			_, err := tun.Write(packet)
			require.NoError(t, err)
			got, err := ReadMessage(peer)
			require.NoError(t, err)
			require.Equal(t, packet, got)
		}
		require.NoError(t, peerA.Close())
		waitDone(t, closedA)
		require.True(t, first.closed.Load())
		for _, src := range []string{"2001:db8::1", "10.0.0.3"} {
			_, ok := c.serverRouter.findConnBySrc(netip.MustParseAddr(src))
			require.False(t, ok)
		}
		got, ok := c.serverRouter.findConnBySrc(netip.MustParseAddr("::ffff:10.0.0.1"))
		require.True(t, ok)
		require.Same(t, second, got)
		require.NoError(t, c.Stop())
		waitDone(t, closedB)
		require.True(t, second.closed.Load())
	})
}

func TestStopWithoutTun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checkGoroutines(t)
		c := NewController(v1.VirtualNetConfig{})
		conn, peer := testPipe(t)
		closed := make(chan struct{})
		c.StartServerConnReadLoop(t.Context(), conn, func() { close(closed) })
		synctest.Wait()
		require.Len(t, c.serverRouter.senders, 1)
		require.NoError(t, c.Stop())
		require.NoError(t, c.Stop())
		waitDone(t, closed)
		_, err := peer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)

		// Registration racing with Stop must not resurrect either router.
		client, clientPeer := testPipe(t)
		c.RegisterClientRoute(t.Context(), "late", nil, client)
		_, err = clientPeer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
		server, serverPeer := testPipe(t)
		late := make(chan struct{})
		c.StartServerConnReadLoop(t.Context(), server, func() { close(late) })
		waitDone(t, late)
		_, err = serverPeer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestConcurrentPeerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checkGoroutines(t)
		c := NewController(v1.VirtualNetConfig{})
		c.tun = libio.WrapReadWriteCloser(nil, io.Discard, nil)
		routes, err := ParseRoutes([]string{"10.0.0.1/32"})
		require.NoError(t, err)
		packet := ipPacket("10.0.0.2", "10.0.0.1")

		var workers, callbacks sync.WaitGroup
		start := make(chan struct{})
		for i := range 16 {
			client, clientPeer := testPipe(t)
			server, serverPeer := testPipe(t)
			c.RegisterClientRoute(t.Context(), "same", routes, client)
			callbacks.Add(1)
			c.StartServerConnReadLoop(t.Context(), server, callbacks.Done)
			require.NoError(t, WriteMessage(serverPeer, packet))

			workers.Go(func() {
				<-start
				for range 64 {
					buf := pool.GetBuf(maxPacketSize)
					n := copy(buf, packet)
					if !c.handlePacket(buf[:n]) {
						pool.PutBuf(buf)
					}
				}
			})
			workers.Go(func() {
				<-start
				if i%2 == 0 {
					c.UnregisterClientRoute("same", client)
				}
				clientPeer.Close()
				serverPeer.Close()
			})
			replacement, _ := testPipe(t)
			workers.Go(func() {
				<-start
				c.RegisterClientRoute(t.Context(), "same", routes, replacement)
				c.UnregisterClientRoute("same", replacement)
			})
		}
		for range 4 {
			workers.Go(func() {
				<-start
				c.Stop()
			})
		}
		done := make(chan struct{})
		go func() {
			workers.Wait()
			callbacks.Wait()
			close(done)
		}()
		close(start)
		waitDone(t, done)
		_, ok := c.clientRouter.findConn(netip.MustParseAddr("10.0.0.1"))
		require.False(t, ok)
		_, ok = c.serverRouter.findConnBySrc(netip.MustParseAddr("10.0.0.2"))
		require.False(t, ok)
	})
}

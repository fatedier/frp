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

package udp

import (
	"bytes"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
)

func TestPacketQueueCopiesDatagramAndDropsBeforeBorrow(t *testing.T) {
	q := NewPacketQueue(1)
	payload := []byte("data")
	local := &net.UDPAddr{IP: net.IP{192, 0, 2, 1}, Port: 80}
	remote := &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 81, Zone: "en0"}
	require.True(t, q.TryPush(payload, local, remote))
	clear(payload)
	clear(local.IP)
	remote.Zone = ""
	clear(remote.IP)

	q.pool.New = func() any { panic("borrowed a slot for a full queue") }
	require.False(t, q.TryPush(payload, nil, nil))
	require.False(t, q.TryPushAddrPort(payload, netip.AddrPort{}))
	ok, err := q.Consume(nil, func(pkt *msg.UDPPacket) error {
		require.Equal(t, "data", string(pkt.Content))
		require.Equal(t, "192.0.2.1:80", pkt.LocalAddr.String())
		require.Equal(t, "[fe80::1%en0]:81", pkt.RemoteAddr.String())
		return io.EOF
	})
	require.True(t, ok)
	require.ErrorIs(t, err, io.EOF)
}

func TestPacketQueueAddrPort(t *testing.T) {
	q := NewPacketQueue(1)
	for _, addr := range []netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.1:53"),
		netip.MustParseAddrPort("[::ffff:192.0.2.1]:53"),
		netip.MustParseAddrPort("[fe80::1%en0]:1234"),
		{},
	} {
		require.True(t, q.TryPushAddrPort(nil, addr))
		q.Consume(nil, func(pkt *msg.UDPPacket) error {
			require.Nil(t, pkt.LocalAddr)
			if !addr.IsValid() {
				require.Nil(t, pkt.RemoteAddr)
			} else {
				require.Equal(t, addr, pkt.RemoteAddr.AddrPort())
				require.Len(t, pkt.RemoteAddr.IP, addr.Addr().BitLen()/8)
			}
			return nil
		})
	}
}

// Force reuse even when the race detector discards a sync.Pool entry.
// The caller must never borrow more than one slot at a time.
func singleSlotQueue() (*PacketQueue, *packetSlot) {
	q := NewPacketQueue(1)
	slot := new(packetSlot)
	q.pool.New = func() any { return slot }
	return q, slot
}

func TestPacketQueueBufferLifetime(t *testing.T) {
	q, slot := singleSlotQueue()
	addr := &net.UDPAddr{IP: net.ParseIP("fe80::1"), Zone: "en0"}
	require.True(t, q.TryPush(make([]byte, maxPooledPacketBufSize), addr, addr))
	q.Drain()
	require.Zero(t, slot.localAddr)
	require.Zero(t, slot.remoteAddr)
	require.Zero(t, slot.pkt)
	require.Equal(t, maxPooledPacketBufSize, cap(slot.buf))

	ok, err := q.Enqueue(nil, func(dst *msg.UDPPacket) (bool, error) {
		require.Equal(t, maxPooledPacketBufSize, cap(dst.Content))
		require.Empty(t, dst.Content)
		require.Equal(t, 16, cap(dst.LocalAddr.IP))
		require.Equal(t, 16, cap(dst.RemoteAddr.IP))
		dst.Content = nil
		return true, nil
	})
	require.True(t, ok)
	require.NoError(t, err)
	q.Drain()
	require.Equal(t, maxPooledPacketBufSize, cap(slot.buf))

	large := make([]byte, maxPooledPacketBufSize+1)
	require.True(t, q.TryPush(large, nil, nil))
	q.Drain()
	require.Nil(t, slot.buf)
	require.True(t, q.TryPush([]byte("small"), nil, nil))
	q.Drain()
	require.Equal(t, 5, cap(slot.buf))
	ok, err = q.Enqueue(nil, func(dst *msg.UDPPacket) (bool, error) {
		dst.Content = large
		return false, io.ErrUnexpectedEOF
	})
	require.False(t, ok)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Nil(t, slot.buf)
	require.Zero(t, slot.pkt)
}

func TestPacketQueueCallbackCleanup(t *testing.T) {
	q, slot := singleSlotQueue()
	require.Panics(t, func() {
		q.Enqueue(nil, func(dst *msg.UDPPacket) (bool, error) {
			dst.LocalAddr.Zone = "en0"
			panic("fill")
		})
	})
	require.Zero(t, slot.pkt)
	require.Zero(t, slot.localAddr)
	require.True(t, q.TryPush([]byte("packet"), nil, nil))
	require.Panics(t, func() {
		q.Consume(nil, func(*msg.UDPPacket) error { panic("consume") })
	})
	require.Zero(t, slot.pkt)
	ok, err := q.Enqueue(nil, func(dst *msg.UDPPacket) (bool, error) {
		dst.Content = make([]byte, 128)
		return false, nil
	})
	require.False(t, ok)
	require.NoError(t, err)
	require.Zero(t, slot.pkt)
	require.Equal(t, 128, cap(slot.buf))

	// Block the handoff without borrowing the test slot a second time.
	q.ch <- new(packetSlot)
	done := make(chan struct{})
	close(done)
	ok, err = q.Enqueue(done, func(*msg.UDPPacket) (bool, error) { return true, nil })
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, slot.pkt)
}

func TestPacketQueueConsumeOrTickAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPacketQueue(1)
		tick := make(chan time.Time, 1)
		tick <- time.Now()
		ok, err := q.ConsumeOrTick(nil, tick, nil, func() error { return io.EOF })
		require.True(t, ok)
		require.ErrorIs(t, err, io.EOF)
		require.True(t, q.TryPush(nil, nil, nil))
		ok, err = q.ConsumeOrTick(nil, tick, func(*msg.UDPPacket) error { return nil }, nil)
		require.True(t, ok)
		require.NoError(t, err)

		done := make(chan struct{})
		close(done)
		ok, err = q.ConsumeOrTick(done, tick, nil, nil)
		require.False(t, ok)
		require.NoError(t, err)
		var wg sync.WaitGroup
		wg.Go(func() { ok, err = q.Consume(nil, nil) })
		synctest.Wait()
		q.Close()
		wg.Wait()
		require.False(t, ok)
		require.NoError(t, err)
		q.Drain()
	})
}

func TestPacketQueueConcurrentDrain(t *testing.T) {
	q := NewPacketQueue(8)
	done := make(chan struct{})
	var producers, readers sync.WaitGroup
	for i := range 4 {
		producers.Go(func() {
			remote := &net.UDPAddr{IP: net.IP{192, 0, 2, byte(i)}, Port: i}
			for range 1000 {
				q.TryPush([]byte{byte(i)}, nil, remote)
			}
		})
	}
	readers.Go(func() {
		for {
			ok, _ := q.Consume(done, func(pkt *msg.UDPPacket) error {
				if int(pkt.Content[0]) != pkt.RemoteAddr.Port || pkt.Content[0] != pkt.RemoteAddr.IP[3] {
					t.Error("mixed datagrams")
				}
				return nil
			})
			if !ok {
				return
			}
		}
	})
	for range 100 {
		q.Drain()
	}
	producers.Wait()
	close(done)
	readers.Wait()
	q.Drain()
	require.Empty(t, q.ch)
}

func BenchmarkPacketQueue(b *testing.B) {
	for _, addr := range []string{"192.0.2.1:53", "[2001:db8::1]:53"} {
		ap := netip.MustParseAddrPort(addr)
		remote := net.UDPAddrFromAddrPort(ap)
		payload := make([]byte, 1200)
		var frame bytes.Buffer
		rw := msg.NewV2BinaryUDPPacketReadWriter(&frame)
		require.NoError(b, rw.WriteMsg(&msg.UDPPacket{LocalAddr: remote, RemoteAddr: remote, Content: payload}))
		encoded := frame.Bytes()
		for _, mode := range []string{"TryPush", "TryPushAddrPort", "EnqueueBinary"} {
			b.Run(mode+"/"+addr, func(b *testing.B) {
				q := NewPacketQueue(1)
				b.ReportAllocs()
				b.SetBytes(int64(len(payload)))
				for b.Loop() {
					switch mode {
					case "TryPush":
						q.TryPush(payload, remote, remote)
					case "TryPushAddrPort":
						q.TryPushAddrPort(payload, ap)
					case "EnqueueBinary":
						frame = *bytes.NewBuffer(encoded)
						_, err := q.Enqueue(nil, func(dst *msg.UDPPacket) (bool, error) {
							_, err := rw.ReadUDPMsgInto(dst)
							return true, err
						})
						if err != nil {
							b.Fatal(err)
						}
					}
					q.Consume(nil, func(*msg.UDPPacket) error { return nil })
				}
			})
		}
	}
}

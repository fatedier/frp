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
	"fmt"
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

func TestPacketQueueConsumeBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPacketQueue(8)
		consume := func(limit int, want ...byte) {
			t.Helper()
			ok, err := q.ConsumeBatch(nil, limit, func(pkts []*msg.UDPPacket) error {
				require.Len(t, pkts, len(want))
				for i, pkt := range pkts {
					require.Equal(t, []byte{want[i]}, pkt.Content)
				}
				return nil
			})
			require.True(t, ok)
			require.NoError(t, err)
		}
		start := time.Now()
		require.True(t, q.TryPush([]byte{0}, nil, nil))
		consume(DefaultMaxBatchPackets, 0)
		require.Equal(t, start, time.Now())

		for i := 1; i <= 7; i++ {
			require.True(t, q.TryPush([]byte{byte(i)}, nil, nil))
		}
		consume(0, 1)
		consume(-1, 2)
		consume(2, 3, 4)
		q.Close()
		consume(DefaultMaxBatchPackets, 5, 6, 7)
		ok, err := q.ConsumeBatch(nil, DefaultMaxBatchPackets, nil)
		require.False(t, ok)
		require.NoError(t, err)
	})
}

func TestPacketQueueConsumeBatchOrTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewPacketQueue(1)
		done := make(chan struct{})
		tick := make(chan time.Time, 1)
		tick <- time.Now()
		ok, err := q.ConsumeBatchOrTick(done, tick, 2, nil, func() error { return io.EOF })
		require.True(t, ok)
		require.ErrorIs(t, err, io.EOF)

		var wg sync.WaitGroup
		wg.Go(func() {
			ok, err = q.ConsumeBatchOrTick(done, tick, 2, func(pkts []*msg.UDPPacket) error {
				return io.ErrUnexpectedEOF
			}, nil)
		})
		synctest.Wait()
		require.True(t, q.TryPush(nil, nil, nil))
		wg.Wait()
		require.True(t, ok)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		close(done)
		ok, err = q.ConsumeBatchOrTick(done, tick, 2, nil, nil)
		require.False(t, ok)
		require.NoError(t, err)
	})
}

func TestPacketQueueBatchCleanup(t *testing.T) {
	for _, mode := range []string{"success", "error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			q := NewPacketQueue(3)
			var slots []*packetSlot
			q.pool.New = func() any {
				slot := new(packetSlot)
				slots = append(slots, slot)
				return slot
			}
			addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
			for range cap(q.ch) {
				require.True(t, q.TryPush([]byte("packet"), addr, addr))
			}
			// Inspect the borrowed storage before any other consumer can reuse it.
			var batch []*msg.UDPPacket
			consume := func() {
				ok, err := q.ConsumeBatch(nil, DefaultMaxBatchPackets, func(pkts []*msg.UDPPacket) error {
					batch = pkts
					switch mode {
					case "panic":
						panic("consume")
					case "error":
						return io.EOF
					}
					return nil
				})
				require.True(t, ok)
				if mode == "error" {
					require.ErrorIs(t, err, io.EOF)
				} else {
					require.NoError(t, err)
				}
			}
			if mode == "panic" {
				require.PanicsWithValue(t, "consume", consume)
			} else {
				consume()
			}
			require.Len(t, batch, cap(q.ch))
			for i, slot := range slots {
				require.Nil(t, batch[i])
				require.Zero(t, slot.pkt)
				require.Zero(t, slot.localAddr)
				require.Zero(t, slot.remoteAddr)
			}
		})
	}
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
	check := func(pkt *msg.UDPPacket) error {
		if int(pkt.Content[0]) != pkt.RemoteAddr.Port || pkt.Content[0] != pkt.RemoteAddr.IP[3] {
			t.Error("mixed datagrams")
		}
		return nil
	}
	readers.Go(func() {
		for {
			ok, _ := q.Consume(done, check)
			if !ok {
				return
			}
		}
	})
	for range 2 {
		readers.Go(func() {
			for {
				ok, _ := q.ConsumeBatch(done, DefaultMaxBatchPackets, func(pkts []*msg.UDPPacket) error {
					for _, pkt := range pkts {
						_ = check(pkt)
					}
					return nil
				})
				if !ok {
					return
				}
			}
		})
	}
	for range 100 {
		q.Drain()
	}
	producers.Wait()
	close(done)
	readers.Wait()
	q.Drain()
	require.Empty(t, q.ch)
}

func BenchmarkPacketQueueConsumeBatch(b *testing.B) {
	for _, mode := range []string{"Batch", "BatchOrTick"} {
		for _, size := range []int{1, DefaultMaxBatchPackets} {
			b.Run(fmt.Sprintf("%s/%d", mode, size), func(b *testing.B) {
				q := NewPacketQueue(size)
				done := make(chan struct{})
				tick := make(chan time.Time)
				payload := make([]byte, 1200)
				onBatch := func(pkts []*msg.UDPPacket) error {
					if len(pkts) != size {
						b.Fatal("incomplete batch")
					}
					return nil
				}
				b.ReportAllocs()
				b.SetBytes(int64(size * len(payload)))
				for b.Loop() {
					for range size {
						q.TryPush(payload, nil, nil)
					}
					if mode == "Batch" {
						q.ConsumeBatch(done, DefaultMaxBatchPackets, onBatch)
					} else {
						q.ConsumeBatchOrTick(done, tick, DefaultMaxBatchPackets, onBatch, nil)
					}
				}
			})
		}
	}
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

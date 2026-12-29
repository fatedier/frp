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
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/fatedier/frp/pkg/msg"
)

const maxPooledPacketBufSize = 4096

type packetSlot struct {
	pkt                   msg.UDPPacket
	buf                   []byte
	localAddr, remoteAddr net.UDPAddr
	localIP, remoteIP     [16]byte
}

// PacketQueue owns its packets. Callbacks must not retain a packet or its contents.
type PacketQueue struct {
	ch   chan *packetSlot
	pool sync.Pool
}

func NewPacketQueue(capacity int) *PacketQueue {
	return &PacketQueue{
		ch:   make(chan *packetSlot, capacity),
		pool: sync.Pool{New: func() any { return new(packetSlot) }},
	}
}

func (q *PacketQueue) putSlot(slot *packetSlot) {
	slot.pkt = msg.UDPPacket{}
	slot.localAddr = net.UDPAddr{}
	slot.remoteAddr = net.UDPAddr{}
	if cap(slot.buf) > maxPooledPacketBufSize {
		slot.buf = nil
	}
	q.pool.Put(slot)
}

func (q *PacketQueue) copyPayload(payload []byte) *packetSlot {
	slot := q.pool.Get().(*packetSlot)
	if cap(slot.buf) < len(payload) {
		slot.buf = make([]byte, len(payload))
	}
	slot.pkt.Content = slot.buf[:len(payload)]
	copy(slot.pkt.Content, payload)
	return slot
}

func copyAddr(dst *net.UDPAddr, ip []byte, src *net.UDPAddr) *net.UDPAddr {
	if src == nil {
		return nil
	}
	ip = append(ip[:0], src.IP...)
	*dst = net.UDPAddr{IP: ip, Port: src.Port, Zone: src.Zone}
	return dst
}

// TryPush copies a datagram without blocking. A full queue drops the packet.
func (q *PacketQueue) TryPush(payload []byte, laddr, raddr *net.UDPAddr) bool {
	if len(q.ch) == cap(q.ch) {
		return false
	}
	slot := q.copyPayload(payload)
	slot.pkt.LocalAddr = copyAddr(&slot.localAddr, slot.localIP[:], laddr)
	slot.pkt.RemoteAddr = copyAddr(&slot.remoteAddr, slot.remoteIP[:], raddr)
	return q.trySend(slot)
}

func (q *PacketQueue) TryPushAddrPort(payload []byte, raddr netip.AddrPort) bool {
	if len(q.ch) == cap(q.ch) {
		return false
	}
	slot := q.copyPayload(payload)
	if raddr.IsValid() {
		ip := raddr.Addr()
		if ip.Is4() {
			v4 := ip.As4()
			slot.remoteAddr.IP = slot.remoteIP[:4]
			copy(slot.remoteAddr.IP, v4[:])
		} else {
			slot.remoteIP = ip.As16()
			slot.remoteAddr.IP = slot.remoteIP[:]
		}
		slot.remoteAddr.Port = int(raddr.Port())
		slot.remoteAddr.Zone = ip.Zone()
		slot.pkt.RemoteAddr = &slot.remoteAddr
	}
	return q.trySend(slot)
}

func (q *PacketQueue) trySend(slot *packetSlot) bool {
	select {
	case q.ch <- slot:
		return true
	default:
		q.putSlot(slot)
		return false
	}
}

// Enqueue lends fill reusable storage. A successful fill transfers ownership to the queue.
func (q *PacketQueue) Enqueue(done <-chan struct{}, fill func(*msg.UDPPacket) (bool, error)) (enqueued bool, err error) {
	slot := q.pool.Get().(*packetSlot)
	defer func() {
		if !enqueued {
			q.putSlot(slot)
		}
	}()

	slot.localAddr.IP = slot.localIP[:0]
	slot.remoteAddr.IP = slot.remoteIP[:0]
	slot.pkt = msg.UDPPacket{Content: slot.buf[:0], LocalAddr: &slot.localAddr, RemoteAddr: &slot.remoteAddr}
	enqueue, err := fill(&slot.pkt)
	// An empty packet can clear Content without invalidating the reusable buffer.
	if size := cap(slot.pkt.Content); size > maxPooledPacketBufSize {
		slot.buf = nil
	} else if size > cap(slot.buf) {
		slot.buf = slot.pkt.Content[:0]
	}
	if err != nil || !enqueue {
		return false, err
	}
	select {
	case q.ch <- slot:
		return true, nil
	case <-done:
		return false, nil
	}
}

func (q *PacketQueue) Consume(done <-chan struct{}, fn func(*msg.UDPPacket) error) (bool, error) {
	return q.ConsumeOrTick(done, nil, fn, nil)
}

func (q *PacketQueue) ConsumeOrTick(
	done <-chan struct{}, tick <-chan time.Time, onPacket func(*msg.UDPPacket) error, onTick func() error,
) (bool, error) {
	select {
	case slot, open := <-q.ch:
		if !open {
			return false, nil
		}
		defer q.putSlot(slot)
		return true, onPacket(&slot.pkt)
	case <-tick:
		return true, onTick()
	case <-done:
		return false, nil
	}
}

// Close must only be called by the sole producer after its last send.
func (q *PacketQueue) Close() {
	close(q.ch)
}

func (q *PacketQueue) Drain() {
	for {
		select {
		case slot, open := <-q.ch:
			if !open {
				return
			}
			q.putSlot(slot)
		default:
			return
		}
	}
}

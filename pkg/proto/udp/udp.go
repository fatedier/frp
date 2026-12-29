// Copyright 2017 fatedier, fatedier@gmail.com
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
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fatedier/golib/pool"

	"github.com/fatedier/frp/pkg/msg"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

func NewUDPPacket(buf []byte, laddr, raddr *net.UDPAddr) *msg.UDPPacket {
	content := make([]byte, len(buf))
	copy(content, buf)
	return &msg.UDPPacket{
		Content:    content,
		LocalAddr:  laddr,
		RemoteAddr: raddr,
	}
}

func GetContent(m *msg.UDPPacket) (buf []byte, err error) {
	return m.Content, nil
}

// The public forwarding APIs accept a caller-owned, possibly already closed sendCh.
// Recover once per sending goroutine, and propagate any unrelated panic.
func recoverClosedSend() {
	if r := recover(); r != nil {
		if err, ok := r.(runtime.Error); !ok || err.Error() != "send on closed channel" {
			panic(r)
		}
	}
}

func ForwardUserConn(udpConn *net.UDPConn, readCh <-chan *msg.UDPPacket, sendCh chan<- *msg.UDPPacket, bufSize int) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case udpMsg, ok := <-readCh:
				if !ok {
					return
				}
				buf, err := GetContent(udpMsg)
				if err == nil {
					_, _ = udpConn.WriteToUDP(buf, udpMsg.RemoteAddr)
				}
			case <-done:
				return
			}
		}
	})
	defer wg.Wait()
	defer close(done)

	buf := pool.GetBuf(bufSize)
	defer pool.PutBuf(buf)
	defer recoverClosedSend()
	for {
		n, remoteAddr, err := udpConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		// NewUDPPacket copies buf[:n], so the read buffer can be reused.
		select {
		case sendCh <- NewUDPPacket(buf[:n], nil, remoteAddr):
		default:
		}
	}
}

// ForwardUserConnQueue forwards datagrams until the listener closes. Both queues stay open.
func ForwardUserConnQueue(udpConn *net.UDPConn, readQ, sendQ *PacketQueue, bufSize int) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			ok, _ := readQ.Consume(done, func(pkt *msg.UDPPacket) error {
				remote := pkt.RemoteAddr
				addr := remote.AddrPort()
				if addr.IsValid() && int(addr.Port()) == remote.Port && (remote.Zone == "" || !addr.Addr().Is4()) {
					_, _ = udpConn.WriteToUDPAddrPort(pkt.Content, addr)
				} else {
					_, _ = udpConn.WriteToUDP(pkt.Content, remote)
				}
				return nil
			})
			if !ok {
				return
			}
		}
	})
	defer wg.Wait()
	defer close(done)

	buf := pool.GetBuf(bufSize)
	defer pool.PutBuf(buf)
	for {
		n, remote, err := udpConn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		sendQ.TryPushAddrPort(buf[:n], remote)
	}
}

const (
	defaultMaxSessions = 16384
	sessionTimeout     = 30 * time.Second
	sessionRefresh     = 5 * time.Second
)

type udpSession struct {
	conn        net.Conn
	start       time.Time
	lastRefresh atomic.Int64  // Monotonic nanoseconds since start.
	ready       chan struct{} // Only used when the first datagram must include a proxy header.

	key           netip.AddrPort
	unrepliedPrev *udpSession
	unrepliedNext *udpSession
	inUnreplied   bool
	replied       atomic.Bool
}

func (s *udpSession) refreshDeadline() {
	last := s.lastRefresh.Load()
	now := time.Since(s.start)
	if now-time.Duration(last) >= sessionRefresh && s.lastRefresh.CompareAndSwap(last, int64(now)) {
		_ = s.conn.SetReadDeadline(time.Now().Add(sessionTimeout))
	}
}

// UDPAddr.String treats IPv4 and mapped IPv6 as the same address. Preserve
// that identity, including zones, which AddrPort drops for four-byte IPv4.
func sessionKey(addr *net.UDPAddr) netip.AddrPort {
	key := addr.AddrPort()
	if !key.IsValid() || int(key.Port()) != addr.Port {
		return netip.AddrPort{}
	}
	ip := key.Addr()
	if addr.Zone == "" {
		return netip.AddrPortFrom(ip.Unmap(), key.Port())
	}
	if ip.Is4() {
		ip = netip.AddrFrom16(ip.As16()).WithZone(addr.Zone)
		return netip.AddrPortFrom(ip, key.Port())
	}
	return key
}

type forwarder struct {
	dstAddr              *net.UDPAddr
	sendCh               chan<- msg.Message
	sendQ                *PacketQueue
	bufSize              int
	proxyProtocolVersion string
	dial                 func(*net.UDPAddr) (net.Conn, error)
	maxSessions          int

	mu            sync.RWMutex
	sessions      map[netip.AddrPort]*udpSession // nil after shutdown
	unrepliedHead *udpSession
	unrepliedTail *udpSession
	writers       sync.WaitGroup
}

func newForwarder(dstAddr *net.UDPAddr, bufSize int, proxyProtocolVersion string) *forwarder {
	return &forwarder{
		dstAddr: dstAddr, bufSize: bufSize, proxyProtocolVersion: proxyProtocolVersion,
		sessions: make(map[netip.AddrPort]*udpSession),
		dial: func(addr *net.UDPAddr) (net.Conn, error) {
			return net.DialUDP("udp", nil, addr)
		},
	}
}

func Forwarder(dstAddr *net.UDPAddr, readCh <-chan *msg.UDPPacket, sendCh chan<- msg.Message, bufSize int, proxyProtocolVersion string) {
	f := newForwarder(dstAddr, bufSize, proxyProtocolVersion)
	f.sendCh = sendCh
	go func() {
		defer f.close()
		for packet := range readCh {
			f.forward(packet)
		}
	}()
}

// ForwarderQueue starts a forwarder that stops when the producer closes readQ.
func ForwarderQueue(dstAddr *net.UDPAddr, readQ, sendQ *PacketQueue, bufSize int, proxyProtocolVersion string) {
	f := newForwarder(dstAddr, bufSize, proxyProtocolVersion)
	f.sendQ = sendQ
	go func() {
		defer f.close()
		for {
			ok, _ := readQ.Consume(nil, func(packet *msg.UDPPacket) error {
				f.forward(packet)
				return nil
			})
			if !ok {
				return
			}
		}
	}()
}

func (f *forwarder) sessionLimit() int {
	if f.maxSessions <= 0 {
		return defaultMaxSessions
	}
	return f.maxSessions
}

// The unreplied queue is ordered by session creation and protected by f.mu.
func (f *forwarder) addUnreplied(s *udpSession) {
	s.unrepliedPrev = f.unrepliedTail
	if f.unrepliedTail == nil {
		f.unrepliedHead = s
	} else {
		f.unrepliedTail.unrepliedNext = s
	}
	f.unrepliedTail = s
	s.inUnreplied = true
}

func (f *forwarder) removeUnreplied(s *udpSession) {
	if !s.inUnreplied {
		return
	}
	prev, next := s.unrepliedPrev, s.unrepliedNext
	if prev == nil {
		f.unrepliedHead = next
	} else {
		prev.unrepliedNext = next
	}
	if next == nil {
		f.unrepliedTail = prev
	} else {
		next.unrepliedPrev = prev
	}
	s.unrepliedPrev, s.unrepliedNext = nil, nil
	s.inUnreplied = false
}

func (f *forwarder) forward(packet *msg.UDPPacket) {
	if packet == nil {
		return
	}
	key := sessionKey(packet.RemoteAddr)
	if !key.IsValid() {
		return
	}

	var first bool
	f.mu.RLock()
	s := f.sessions[key]
	if s != nil {
		f.mu.RUnlock()
	} else {
		drop := f.sessions == nil || (len(f.sessions) >= f.sessionLimit() && f.unrepliedHead == nil)
		f.mu.RUnlock()
		if drop {
			return
		}
		s, first = f.openSession(key, packet.RemoteAddr)
		if s == nil {
			return
		}
	}

	buf := packet.Content
	if s.ready != nil {
		if first {
			header, err := netpkg.BuildProxyProtocolHeader(packet.RemoteAddr, f.dstAddr, f.proxyProtocolVersion)
			if err == nil {
				buf = append(header, buf...)
			}
		} else {
			<-s.ready
		}
	}
	if _, err := s.conn.Write(buf); err != nil {
		f.removeSession(key, s)
	} else {
		s.refreshDeadline()
	}
	if first && s.ready != nil {
		close(s.ready)
	}
}

func (f *forwarder) openSession(key netip.AddrPort, remote *net.UDPAddr) (*udpSession, bool) {
	conn, err := f.dial(f.dstAddr)
	if err != nil {
		return nil, false
	}
	s := &udpSession{key: key, conn: conn, start: time.Now()}
	_ = conn.SetReadDeadline(s.start.Add(sessionTimeout))
	if f.proxyProtocolVersion != "" {
		s.ready = make(chan struct{})
	}

	var victim *udpSession
	f.mu.Lock()
	if winner := f.sessions[key]; winner != nil || f.sessions == nil {
		f.mu.Unlock()
		_ = conn.Close()
		return winner, false
	}
	if len(f.sessions) >= f.sessionLimit() {
		for f.unrepliedHead != nil {
			candidate := f.unrepliedHead
			f.removeUnreplied(candidate)
			// readReplies marks the first reply before acquiring f.mu.
			if candidate.replied.Load() {
				continue
			}
			if f.sessions[candidate.key] == candidate {
				victim = candidate
				delete(f.sessions, candidate.key)
				break
			}
		}
		if victim == nil {
			f.mu.Unlock()
			_ = conn.Close()
			return nil, false
		}
	}
	f.sessions[key] = s
	f.addUnreplied(s)
	// Replies outlive the packet slot, including its IP storage.
	clonedRemote := *remote
	clonedRemote.IP = slices.Clone(remote.IP)
	f.writers.Go(func() { f.readReplies(key, &clonedRemote, s) })
	f.mu.Unlock()
	if victim != nil {
		_ = victim.conn.Close()
	}
	return s, true
}

func (f *forwarder) readReplies(key netip.AddrPort, remote *net.UDPAddr, s *udpSession) {
	defer f.removeSession(key, s)
	buf := pool.GetBuf(f.bufSize)
	defer pool.PutBuf(buf)
	defer recoverClosedSend()
	for {
		n, err := s.conn.Read(buf)
		if err != nil {
			return
		}
		if !s.replied.Load() && s.replied.CompareAndSwap(false, true) {
			f.mu.Lock()
			f.removeUnreplied(s)
			f.mu.Unlock()
		}
		s.refreshDeadline()
		if f.sendQ != nil {
			f.sendQ.TryPush(buf[:n], nil, remote)
			continue
		}
		select {
		case f.sendCh <- NewUDPPacket(buf[:n], nil, remote):
		default:
		}
	}
}

func (f *forwarder) removeSession(key netip.AddrPort, s *udpSession) {
	f.mu.Lock()
	if f.sessions[key] == s {
		delete(f.sessions, key)
	}
	f.removeUnreplied(s)
	f.mu.Unlock()
	_ = s.conn.Close()
}

func (f *forwarder) close() {
	f.mu.Lock()
	sessions := f.sessions
	f.sessions = nil
	f.unrepliedHead, f.unrepliedTail = nil, nil
	for _, s := range sessions {
		s.unrepliedPrev, s.unrepliedNext = nil, nil
		s.inUnreplied = false
	}
	f.mu.Unlock()
	for _, s := range sessions {
		_ = s.conn.Close()
	}
	f.writers.Wait()
	if f.sendQ != nil {
		f.sendQ.Drain()
	}
}

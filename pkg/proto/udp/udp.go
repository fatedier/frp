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

const (
	sessionTimeout = 30 * time.Second
	sessionRefresh = 5 * time.Second
)

type udpSession struct {
	conn        net.Conn
	start       time.Time
	lastRefresh atomic.Int64  // Monotonic nanoseconds since start.
	ready       chan struct{} // Only used when the first datagram must include a proxy header.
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
	bufSize              int
	proxyProtocolVersion string
	dial                 func(*net.UDPAddr) (net.Conn, error)

	mu       sync.RWMutex
	sessions map[netip.AddrPort]*udpSession // nil after shutdown
	writers  sync.WaitGroup
}

func Forwarder(dstAddr *net.UDPAddr, readCh <-chan *msg.UDPPacket, sendCh chan<- msg.Message, bufSize int, proxyProtocolVersion string) {
	f := &forwarder{
		dstAddr: dstAddr, sendCh: sendCh, bufSize: bufSize, proxyProtocolVersion: proxyProtocolVersion,
		sessions: make(map[netip.AddrPort]*udpSession),
		dial: func(addr *net.UDPAddr) (net.Conn, error) {
			return net.DialUDP("udp", nil, addr)
		},
	}
	go func() {
		defer f.close()
		for packet := range readCh {
			f.forward(packet)
		}
	}()
}

func (f *forwarder) forward(packet *msg.UDPPacket) {
	if packet == nil {
		return
	}
	key := sessionKey(packet.RemoteAddr)
	if !key.IsValid() {
		return
	}
	f.mu.RLock()
	s, closed := f.sessions[key], f.sessions == nil
	f.mu.RUnlock()
	if closed {
		return
	}

	var first bool
	if s == nil {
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
	s := &udpSession{conn: conn, start: time.Now()}
	_ = conn.SetReadDeadline(s.start.Add(sessionTimeout))
	if f.proxyProtocolVersion != "" {
		s.ready = make(chan struct{})
	}

	f.mu.Lock()
	if winner := f.sessions[key]; winner != nil || f.sessions == nil {
		f.mu.Unlock()
		_ = conn.Close()
		return winner, false
	}
	f.sessions[key] = s
	f.writers.Go(func() { f.readReplies(key, remote, s) })
	f.mu.Unlock()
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
		s.refreshDeadline()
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
	f.mu.Unlock()
	_ = s.conn.Close()
}

func (f *forwarder) close() {
	f.mu.Lock()
	sessions := f.sessions
	f.sessions = nil
	f.mu.Unlock()
	for _, s := range sessions {
		_ = s.conn.Close()
	}
	f.writers.Wait()
}

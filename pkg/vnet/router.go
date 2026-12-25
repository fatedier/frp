// Copyright 2025 The frp Authors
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
	"io"
	"net"
	"net/netip"
	"sync"
)

type routeElement struct {
	routes []netip.Prefix
	sender *peerSender
}

type clientRouter struct {
	mu     sync.RWMutex
	routes map[string]*routeElement // Nil after stop.
}

func newClientRouter() *clientRouter {
	return &clientRouter{routes: make(map[string]*routeElement)}
}

func routePrefixes(routes []net.IPNet) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(routes))
	for _, route := range routes {
		ip, ok := netip.AddrFromSlice(route.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		ones, bits := route.Mask.Size()
		if ip.Is4() && bits == 128 && ones >= 96 {
			ones, bits = ones-96, 32
		}
		if bits != ip.BitLen() {
			continue
		}
		prefixes = append(prefixes, netip.PrefixFrom(ip, ones).Masked())
	}
	return prefixes
}

// addRoute reports whether the connection needs a new read loop.
func (r *clientRouter) addRoute(name string, routes []net.IPNet, conn io.ReadWriteCloser) bool {
	prefixes := routePrefixes(routes)
	r.mu.Lock()
	if r.routes == nil {
		r.mu.Unlock()
		conn.Close()
		return false
	}
	sender := r.senderForConnLocked(conn)
	start := sender == nil
	if start {
		sender = newPeerSender(conn)
	}
	old := r.routes[name]
	r.routes[name] = &routeElement{routes: prefixes, sender: sender}
	retire := old != nil && old.sender != sender && r.senderForConnLocked(old.sender.conn) == nil
	r.mu.Unlock()

	if retire {
		old.sender.close()
	}
	return start
}

func (r *clientRouter) senderForConnLocked(conn io.Writer) *peerSender {
	for _, route := range r.routes {
		if route.sender.conn == conn {
			return route.sender
		}
	}
	return nil
}

func (r *clientRouter) findConn(dst netip.Addr) (*peerSender, bool) {
	dst = dst.Unmap()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, re := range r.routes {
		for _, route := range re.routes {
			if route.Contains(dst) {
				return re.sender, true
			}
		}
	}
	return nil, false
}

func (r *clientRouter) delRoute(name string, conn io.Writer) bool {
	r.mu.Lock()
	re := r.routes[name]
	if re == nil || re.sender.conn != conn {
		r.mu.Unlock()
		return false
	}
	delete(r.routes, name)
	retire := r.senderForConnLocked(conn) == nil
	r.mu.Unlock()
	if retire {
		re.sender.close()
	}
	return true
}

func (r *clientRouter) removeConnRoute(conn io.Writer) {
	r.mu.Lock()
	var sender *peerSender
	for name, re := range r.routes {
		if re.sender.conn == conn {
			delete(r.routes, name)
			sender = re.sender
		}
	}
	r.mu.Unlock()
	if sender != nil {
		sender.close()
	}
}

func (r *clientRouter) stop() {
	r.mu.Lock()
	routes := r.routes
	r.routes = nil
	r.mu.Unlock()
	for _, re := range routes {
		re.sender.close()
	}
}

type serverRouter struct {
	mu         sync.RWMutex
	srcIPConns map[netip.Addr]*peerSender
	// Keep peers reachable even before their first packet or after an IP takeover.
	senders map[io.ReadWriteCloser]*peerSender
}

func newServerRouter() *serverRouter {
	return &serverRouter{
		srcIPConns: make(map[netip.Addr]*peerSender),
		senders:    make(map[io.ReadWriteCloser]*peerSender),
	}
}

func (r *serverRouter) addConn(conn io.ReadWriteCloser) *peerSender {
	r.mu.Lock()
	if r.senders == nil {
		r.mu.Unlock()
		conn.Close()
		return nil
	}
	defer r.mu.Unlock()
	if r.senders[conn] != nil {
		return nil
	}
	sender := newPeerSender(conn)
	r.senders[conn] = sender
	return sender
}

func (r *serverRouter) findConnBySrc(src netip.Addr) (*peerSender, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sender, ok := r.srcIPConns[src.Unmap()]
	return sender, ok
}

func (r *serverRouter) registerSrcIP(src netip.Addr, sender *peerSender) {
	if current, ok := r.findConnBySrc(src); ok && current == sender {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.senders[sender.conn] == sender {
		r.srcIPConns[src.Unmap()] = sender
	}
}

func (r *serverRouter) cleanupConnIPs(sender *peerSender) {
	r.mu.Lock()
	delete(r.senders, sender.conn)
	for ip, mapped := range r.srcIPConns {
		if mapped == sender {
			delete(r.srcIPConns, ip)
		}
	}
	r.mu.Unlock()
	sender.close()
}

func (r *serverRouter) stop() {
	r.mu.Lock()
	senders := r.senders
	r.senders = nil
	r.srcIPConns = nil
	r.mu.Unlock()
	for _, sender := range senders {
		sender.close()
	}
}

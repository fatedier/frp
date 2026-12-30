// Copyright 2019 fatedier, fatedier@gmail.com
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
	"crypto/cipher"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"

	libcrypto "github.com/fatedier/golib/crypto"

	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
)

type listenerBundle struct {
	l          *netpkg.InternalListener
	sk         string
	encBlock   cipher.Block
	allowUsers []string
}

// Manager for visitor listeners.
type Manager struct {
	listeners map[string]*listenerBundle

	mu sync.RWMutex
}

func NewManager() *Manager {
	return &Manager{
		listeners: make(map[string]*listenerBundle),
	}
}

func (vm *Manager) Listen(name string, sk string, allowUsers []string) (*netpkg.InternalListener, error) {
	block, err := libcrypto.NewBlock([]byte(sk))
	if err != nil {
		return nil, fmt.Errorf("derive visitor encryption block: %w", err)
	}

	vm.mu.Lock()
	defer vm.mu.Unlock()

	if _, ok := vm.listeners[name]; ok {
		return nil, fmt.Errorf("custom listener for [%s] is repeated", name)
	}

	l := netpkg.NewInternalListener()
	vm.listeners[name] = &listenerBundle{
		l:          l,
		sk:         sk,
		encBlock:   block,
		allowUsers: allowUsers,
	}
	return l, nil
}

// PreparedConn represents an admitted visitor connection whose listener slot
// has been reserved without exposing the connection to Accept yet.
type PreparedConn struct {
	reservation *netpkg.InternalListenerReservation
	conn        net.Conn
}

// Commit publishes the prepared connection to the listener's Accept.
// If the listener was closed before Commit, Commit closes the prepared
// connection (including any encryption/compression wrappers) and returns net.ErrClosed.
func (p *PreparedConn) Commit() error {
	if p == nil {
		return net.ErrClosed
	}
	err := p.reservation.Commit(p.conn)
	if errors.Is(err, net.ErrClosed) && p.conn != nil {
		_ = p.conn.Close()
	}
	return err
}

// Cancel releases the reserved listener slot and closes the prepared connection
// if it has not already been committed or canceled.
func (p *PreparedConn) Cancel() {
	if p == nil {
		return
	}
	if p.reservation.Cancel() && p.conn != nil {
		_ = p.conn.Close()
	}
}

// PrepareConn validates visitor authorization, reserves a listener queue slot,
// and wraps conn for delivery without exposing it to Accept until Commit is called.
// On error, ownership of the original raw conn remains with the caller.
func (vm *Manager) PrepareConn(name string, conn net.Conn, timestamp int64, signKey string,
	useEncryption bool, useCompression bool, visitorUser string,
	wireProtocol string, udpPacketCodecs ...string,
) (*PreparedConn, error) {
	udpPacketCodec := ""
	if len(udpPacketCodecs) > 0 {
		udpPacketCodec = udpPacketCodecs[0]
	}
	vm.mu.RLock()
	defer vm.mu.RUnlock()

	l, ok := vm.listeners[name]
	if !ok {
		return nil, fmt.Errorf("custom listener for [%s] doesn't exist", name)
	}
	if util.GetAuthKey(l.sk, timestamp) != signKey {
		return nil, fmt.Errorf("visitor connection of [%s] auth failed", name)
	}
	if !slices.Contains(l.allowUsers, visitorUser) && !slices.Contains(l.allowUsers, "*") {
		return nil, fmt.Errorf("visitor connection of [%s] user [%s] not allowed", name, visitorUser)
	}

	// Reserve the listener slot before wrapping conn so closed/full rejections
	// leave the original raw conn untouched for error responses and avoid codec churn.
	reservation, err := l.l.Reserve()
	if err != nil {
		return nil, err
	}

	wrapped := conn
	if useEncryption {
		if wrapped, err = netpkg.WithEncryptionBlockConn(wrapped, l.encBlock); err != nil {
			reservation.Cancel()
			return nil, fmt.Errorf("create encryption connection failed: %w", err)
		}
	}
	if useCompression {
		wrapped = netpkg.WithCompressionConn(wrapped)
	}
	return &PreparedConn{
		reservation: reservation,
		conn: &wireProtocolConn{
			Conn:           wrapped,
			wireProtocol:   wireProtocol,
			udpPacketCodec: udpPacketCodec,
		},
	}, nil
}

func (vm *Manager) NewConn(name string, conn net.Conn, timestamp int64, signKey string,
	useEncryption bool, useCompression bool, visitorUser string,
	wireProtocol string, udpPacketCodecs ...string,
) error {
	prepared, err := vm.PrepareConn(name, conn, timestamp, signKey,
		useEncryption, useCompression, visitorUser, wireProtocol, udpPacketCodecs...)
	if err != nil {
		return err
	}
	return prepared.Commit()
}

type wireProtocolConn struct {
	net.Conn
	wireProtocol   string
	udpPacketCodec string
}

func (c *wireProtocolConn) WireProtocol() string {
	return c.wireProtocol
}

func (c *wireProtocolConn) UDPPacketCodec() string {
	return c.udpPacketCodec
}

func (c *wireProtocolConn) NetConn() net.Conn {
	return c.Conn
}

func (vm *Manager) CloseListener(name string) {
	vm.mu.Lock()
	defer vm.mu.Unlock()

	delete(vm.listeners, name)
}

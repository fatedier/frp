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

func (vm *Manager) NewConn(name string, conn net.Conn, timestamp int64, signKey string,
	useEncryption bool, useCompression bool, visitorUser string,
	wireProtocol string, udpPacketCodecs ...string,
) (err error) {
	udpPacketCodec := ""
	if len(udpPacketCodecs) > 0 {
		udpPacketCodec = udpPacketCodecs[0]
	}
	vm.mu.RLock()
	defer vm.mu.RUnlock()

	if l, ok := vm.listeners[name]; ok {
		if util.GetAuthKey(l.sk, timestamp) != signKey {
			err = fmt.Errorf("visitor connection of [%s] auth failed", name)
			return
		}

		if !slices.Contains(l.allowUsers, visitorUser) && !slices.Contains(l.allowUsers, "*") {
			err = fmt.Errorf("visitor connection of [%s] user [%s] not allowed", name, visitorUser)
			return
		}

		// On failure the service still needs the raw connection to send NewVisitorConnResp.
		if useEncryption {
			if conn, err = netpkg.WithEncryptionBlockConn(conn, l.encBlock); err != nil {
				err = fmt.Errorf("create encryption connection failed: %w", err)
				return
			}
		}
		if useCompression {
			conn = netpkg.WithCompressionConn(conn)
		}
		err = l.l.TryPutConn(&wireProtocolConn{
			Conn:           conn,
			wireProtocol:   wireProtocol,
			udpPacketCodec: udpPacketCodec,
		})
	} else {
		err = fmt.Errorf("custom listener for [%s] doesn't exist", name)
		return
	}
	return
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

func (vm *Manager) CloseListener(name string) {
	vm.mu.Lock()
	defer vm.mu.Unlock()

	delete(vm.listeners, name)
}

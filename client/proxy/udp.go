// Copyright 2023 The frp Authors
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

//go:build !frps

package proxy

import (
	"errors"
	"io"
	"net"
	"reflect"
	"strconv"
	"sync"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/udp"
)

func init() {
	RegisterProxyFactory(reflect.TypeFor[*v1.UDPProxyConfig](), NewUDPProxy)
}

type UDPProxy struct {
	*BaseProxy

	cfg *v1.UDPProxyConfig

	localAddr *net.UDPAddr
	closeCh   chan struct{}
	closed    bool
}

func NewUDPProxy(baseProxy *BaseProxy, cfg v1.ProxyConfigurer) Proxy {
	unwrapped, ok := cfg.(*v1.UDPProxyConfig)
	if !ok {
		return nil
	}
	return &UDPProxy{
		BaseProxy: baseProxy,
		cfg:       unwrapped,
	}
}

func (pxy *UDPProxy) Run() (err error) {
	if err := pxy.initEncryption(); err != nil {
		return err
	}
	pxy.localAddr, err = net.ResolveUDPAddr("udp", net.JoinHostPort(pxy.cfg.LocalIP, strconv.Itoa(pxy.cfg.LocalPort)))
	if err != nil {
		return
	}
	return
}

func (pxy *UDPProxy) Close() {
	pxy.mu.Lock()
	defer pxy.mu.Unlock()

	if !pxy.closed {
		pxy.closed = true
		if pxy.closeCh != nil {
			close(pxy.closeCh)
		}
	}
}

func (pxy *UDPProxy) InWorkConn(conn net.Conn, _ *msg.StartWorkConn) {
	pxy.mu.Lock()
	if pxy.closed {
		pxy.mu.Unlock()
		_ = conn.Close()
		return
	}
	if pxy.closeCh != nil {
		close(pxy.closeCh)
	}
	closeCh := make(chan struct{})
	pxy.closeCh = closeCh
	pxy.mu.Unlock()

	pxy.startUDPWorkConn(conn, pxy.localAddr, closeCh, pxy.cfg.Transport.ProxyProtocolVersion)
}

// UDP replaces one work connection at a time. SUDP can have several connections
// sharing the proxy's close signal. Each connection owns its own packet queues.
func (pxy *BaseProxy) startUDPWorkConn(conn net.Conn, localAddr *net.UDPAddr, closeCh <-chan struct{}, proxyProtocolVersion string) {
	readQ, sendQ := pxy.startUDPPacketIO(conn, closeCh)
	if readQ != nil {
		udp.ForwarderQueue(localAddr, readQ, sendQ, int(pxy.clientCfg.UDPPacketSize), proxyProtocolVersion)
	}
}

func (pxy *BaseProxy) startUDPPacketIO(conn net.Conn, closeCh <-chan struct{}) (readQ, sendQ *udp.PacketQueue) {
	select {
	case <-closeCh:
		_ = conn.Close()
		return nil, nil
	default:
	}
	xl := pxy.xl
	if xl.IsDebugEnabled() {
		xl.Debugf("incoming a new work connection for %s proxy, %s", pxy.baseCfg.Type, conn.RemoteAddr().String())
	}
	workConn, err := pxy.wrapWorkConn(conn, pxy.encryptionBlock)
	if err != nil {
		xl.Errorf("wrap work connection: %v", err)
		return nil, nil
	}
	writer := udp.NewCoalesceWriter(workConn)
	payloadRW, err := msg.NewUDPPacketReadWriter(writer, pxy.clientCfg.Transport.WireProtocol, pxy.udpPacketCodec)
	if err != nil {
		xl.Errorf("create UDP packet read writer: %v", err)
		_ = workConn.Close()
		return nil, nil
	}

	readQ = udp.NewPacketQueue(1024)
	sendQ = udp.NewPacketQueue(1024)
	done := make(chan struct{})
	isCloseError := func(err error) bool {
		select {
		case <-done:
			return true
		case <-closeCh:
			return true
		default:
			return errors.Is(err, net.ErrClosed)
		}
	}
	stop := sync.OnceFunc(func() {
		close(done)
		_ = workConn.Close()
		_ = workConn.SetDeadline(time.Unix(1, 0))
		xl.Debugf("udp work connection closed")
	})
	go func() {
		select {
		case <-closeCh:
			stop()
		case <-done:
		}
	}()

	// Only this reader sends to readQ. Closing it shuts down the forwarder.
	go func() {
		defer stop()
		defer readQ.Close()
		for {
			ok, err := readQ.Enqueue(done, func(dst *msg.UDPPacket) (bool, error) {
				if err := msg.ReadUDPPacketOnlyInto(payloadRW, dst); err != nil {
					return false, err
				}
				if xl.IsTraceEnabled() {
					xl.Tracef("get udp packet from workConn, len: %d", len(dst.Content))
				}
				return true, nil
			})
			if err != nil && !isCloseError(err) && !errors.Is(err, io.EOF) {
				xl.Warnf("read from workConn for udp error: %v", err)
			}
			if !ok {
				return
			}
		}
	}()

	// The forwarder drains sendQ after all session readers exit.
	go func() {
		defer stop()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		writePacket := func(packet *msg.UDPPacket) error {
			if xl.IsTraceEnabled() {
				xl.Tracef("send udp packet to workConn, len: %d, remote: %v", len(packet.Content), packet.RemoteAddr)
			}
			return payloadRW.WriteMsg(packet)
		}
		onBatch := func(pkts []*msg.UDPPacket) error {
			return writer.WriteBatch(pkts, writePacket)
		}
		onTick := func() error {
			xl.Tracef("send ping message to udp workConn")
			return payloadRW.WriteMsg(&msg.Ping{})
		}
		for {
			ok, err := sendQ.ConsumeBatchOrTick(done, ticker.C, udp.DefaultMaxBatchPackets, onBatch, onTick)
			if err != nil && !isCloseError(err) {
				xl.Warnf("udp work write error: %v", err)
			}
			if !ok || err != nil {
				return
			}
		}
	}()

	return readQ, sendQ
}

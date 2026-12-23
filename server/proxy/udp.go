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

package proxy

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fatedier/golib/errors"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/udp"
	"github.com/fatedier/frp/server/metrics"
)

const udpMetricsFlushBytes = 64 * 1024

var udpMetricsFlushInterval = time.Second

func init() {
	RegisterProxyFactory(reflect.TypeFor[*v1.UDPProxyConfig](), NewUDPProxy)
}

type UDPProxy struct {
	*BaseProxy
	cfg *v1.UDPProxyConfig

	realBindPort int

	// udpConn is the listener of udp packages
	udpConn *net.UDPConn

	// there are always only one workConn at the same time
	// get another one if it closed
	workConn net.Conn

	// sendCh is used for sending packages to workConn
	sendCh chan *msg.UDPPacket

	// readCh is used for reading packages from workConn
	readCh chan *msg.UDPPacket

	isClosed bool
}

func NewUDPProxy(baseProxy *BaseProxy) Proxy {
	unwrapped, ok := baseProxy.GetConfigurer().(*v1.UDPProxyConfig)
	if !ok {
		return nil
	}
	baseProxy.usedPortsNum = 1
	return &UDPProxy{
		BaseProxy: baseProxy,
		cfg:       unwrapped,
	}
}

func (pxy *UDPProxy) Run() (remoteAddr string, err error) {
	xl := pxy.xl
	pxy.realBindPort, err = pxy.rc.UDPPortManager.Acquire(pxy.name, pxy.cfg.RemotePort)
	if err != nil {
		return "", fmt.Errorf("acquire port %d error: %v", pxy.cfg.RemotePort, err)
	}
	defer func() {
		if err != nil {
			pxy.rc.UDPPortManager.Release(pxy.realBindPort)
		}
	}()

	remoteAddr = fmt.Sprintf(":%d", pxy.realBindPort)
	pxy.cfg.RemotePort = pxy.realBindPort
	addr, errRet := net.ResolveUDPAddr("udp", net.JoinHostPort(pxy.serverCfg.ProxyBindAddr, strconv.Itoa(pxy.realBindPort)))
	if errRet != nil {
		err = errRet
		return
	}
	udpConn, errRet := net.ListenUDP("udp", addr)
	if errRet != nil {
		err = errRet
		xl.Warnf("listen udp port error: %v", err)
		return
	}
	xl.Infof("udp proxy listen port [%d]", pxy.cfg.RemotePort)

	pxy.udpConn = udpConn
	pxy.sendCh = make(chan *msg.UDPPacket, 1024)
	pxy.readCh = make(chan *msg.UDPPacket, 1024)

	go func() {
		// Sleep a while for waiting control send the NewProxyResp to client.
		time.Sleep(500 * time.Millisecond)
		for {
			pxy.mu.RLock()
			closed := pxy.isClosed
			pxy.mu.RUnlock()
			if closed {
				return
			}
			workConn, err := pxy.GetWorkConnFromPool(nil, nil)
			if err != nil {
				time.Sleep(1 * time.Second)
				continue
			}
			workConn, err = pxy.wrapWorkConn(workConn)
			if err != nil {
				xl.Errorf("wrap work connection: %v", err)
				continue
			}

			// Plain UDP payload follows the negotiated wire protocol for message framing.
			payloadRW, err := msg.NewUDPPacketReadWriter(workConn, pxy.wireProtocol, pxy.udpPacketCodec)
			if err != nil {
				xl.Errorf("create UDP packet read writer: %v", err)
				_ = workConn.Close()
				continue
			}
			pxy.runWorkConn(workConn, payloadRW)
		}
	}()

	// Read from user connections and send wrapped udp message to sendCh (forwarded by workConn).
	// Client will transfor udp message to local udp service and waiting for response for a while.
	// Response will be wrapped to be forwarded by work connection to server.
	// Close readCh and sendCh at the end.
	go func() {
		udp.ForwardUserConn(udpConn, pxy.readCh, pxy.sendCh, int(pxy.serverCfg.UDPPacketSize))
		pxy.Close()
	}()
	return remoteAddr, nil
}

func (pxy *UDPProxy) runWorkConn(workConn net.Conn, payloadRW msg.ReadWriter) {
	pxy.mu.Lock()
	if pxy.isClosed {
		pxy.mu.Unlock()
		_ = workConn.Close()
		return
	}
	oldConn := pxy.workConn
	pxy.workConn = workConn
	pxy.mu.Unlock()
	if oldConn != nil {
		_ = oldConn.Close()
	}

	xl := pxy.xl
	name := pxy.GetName()
	proxyType := pxy.GetConfigurer().GetBaseConfig().Type
	payloadConn := msg.NewConn(workConn, payloadRW)

	var pendingIn, pendingOut atomic.Int64
	flushIn := func() {
		if n := pendingIn.Swap(0); n > 0 {
			metrics.Server.AddTrafficIn(name, proxyType, n)
		}
	}
	flushOut := func() {
		if n := pendingOut.Swap(0); n > 0 {
			metrics.Server.AddTrafficOut(name, proxyType, n)
		}
	}

	// Start the timer on demand so blocked writes cannot delay a flush.
	var (
		flushMu    sync.Mutex
		flushTimer *time.Timer
		flushDone  bool
		flushWG    sync.WaitGroup
	)
	flushFn := func() {
		defer flushWG.Done()
		flushIn()
		flushOut()

		// A packet may have arrived after its counter was swapped.
		flushMu.Lock()
		if !flushDone && (pendingIn.Load() > 0 || pendingOut.Load() > 0) {
			flushWG.Add(1)
			flushTimer.Reset(udpMetricsFlushInterval)
		} else {
			flushTimer = nil
		}
		flushMu.Unlock()
	}
	scheduleFlush := func() {
		flushMu.Lock()
		if !flushDone && flushTimer == nil {
			flushWG.Add(1)
			flushTimer = time.AfterFunc(udpMetricsFlushInterval, flushFn)
		}
		flushMu.Unlock()
	}
	addPending := func(pending *atomic.Int64, n int64, flush func()) {
		if n <= 0 {
			return
		}
		total := pending.Add(n)
		if total >= udpMetricsFlushBytes {
			flush()
		} else if total == n {
			scheduleFlush()
		}
	}
	stopFlush := func() {
		flushMu.Lock()
		flushDone = true
		if flushTimer != nil && flushTimer.Stop() {
			flushTimer = nil
			flushWG.Done()
		}
		flushMu.Unlock()
		flushWG.Wait()
		flushIn()
		flushOut()
	}

	workConnReaderFn := func() {
		for {
			var (
				rawMsg msg.Message
				errRet error
			)
			xl.Tracef("loop waiting message from udp workConn")
			// client will send heartbeat in workConn for keeping alive
			_ = payloadConn.SetReadDeadline(time.Now().Add(time.Duration(60) * time.Second))
			if rawMsg, errRet = payloadConn.ReadMsg(); errRet != nil {
				xl.Warnf("read from workConn for udp error: %v", errRet)
				_ = payloadConn.Close()
				return
			}
			if err := payloadConn.SetReadDeadline(time.Time{}); err != nil {
				xl.Warnf("set read deadline error: %v", err)
			}
			switch m := rawMsg.(type) {
			case *msg.Ping:
				xl.Tracef("udp work conn get ping message")
				continue
			case *msg.UDPPacket:
				if errRet := errors.PanicToError(func() {
					xl.Tracef("get udp message from workConn, len: %d", len(m.Content))
					pxy.readCh <- m
					addPending(&pendingOut, int64(len(m.Content)), flushOut)
				}); errRet != nil {
					_ = payloadConn.Close()
					xl.Infof("reader goroutine for udp work connection closed")
					return
				}
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	workConnSenderFn := func() {
		for {
			select {
			case udpMsg, ok := <-pxy.sendCh:
				if !ok {
					xl.Infof("sender goroutine for udp work connection closed")
					return
				}
				if errRet := payloadConn.WriteMsg(udpMsg); errRet != nil {
					xl.Infof("sender goroutine for udp work connection closed: %v", errRet)
					_ = payloadConn.Close()
					return
				}
				xl.Tracef("send message to udp workConn, len: %d", len(udpMsg.Content))
				addPending(&pendingIn, int64(len(udpMsg.Content)), flushIn)
			case <-ctx.Done():
				xl.Infof("sender goroutine for udp work connection closed")
				return
			}
		}
	}

	// Drain both counters after the reader and sender have stopped.
	var sender sync.WaitGroup
	sender.Go(workConnSenderFn)
	workConnReaderFn()
	cancel()
	// A graceful QUIC close can leave a flow-controlled write blocked.
	_ = payloadConn.SetWriteDeadline(time.Unix(1, 0))
	sender.Wait()
	stopFlush()
}

func (pxy *UDPProxy) Close() {
	pxy.mu.Lock()
	defer pxy.mu.Unlock()
	if !pxy.isClosed {
		pxy.isClosed = true

		pxy.BaseProxy.Close()
		if pxy.workConn != nil {
			pxy.workConn.Close()
		}
		pxy.udpConn.Close()

		// all channels only closed here
		close(pxy.readCh)
		close(pxy.sendCh)
	}
	pxy.rc.UDPPortManager.Release(pxy.realBindPort)
}

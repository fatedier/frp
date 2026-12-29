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
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/udp"
	"github.com/fatedier/frp/server/metrics"
)

const (
	udpMetricsFlushBytes = 64 * 1024
	udpReadTimeout       = 60 * time.Second
	udpDeadlineRefresh   = 10 * time.Second
)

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

	workConn *udpWorkConn

	// Shared across work connection rotations.
	sendQ, readQ *udp.PacketQueue

	isClosed bool
}

type udpWorkConn struct {
	conn net.Conn
	done chan struct{}
	once sync.Once
}

func (c *udpWorkConn) stop() {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
		// A graceful close can leave a yamux read or a flow-controlled QUIC write blocked.
		_ = c.conn.SetDeadline(time.Unix(1, 0))
	})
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
	pxy.sendQ = udp.NewPacketQueue(1024)
	pxy.readQ = udp.NewPacketQueue(1024)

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

			pxy.runWorkConn(workConn)
		}
	}()

	go func() {
		udp.ForwardUserConnQueue(udpConn, pxy.readQ, pxy.sendQ, int(pxy.serverCfg.UDPPacketSize))
		pxy.Close()
	}()
	return remoteAddr, nil
}

func (pxy *UDPProxy) runWorkConn(workConn net.Conn) {
	xl := pxy.xl
	writer := udp.NewCoalesceWriter(workConn)
	payloadRW, err := msg.NewUDPPacketReadWriter(writer, pxy.wireProtocol, pxy.udpPacketCodec)
	if err != nil {
		xl.Errorf("create UDP packet read writer: %v", err)
		_ = workConn.Close()
		return
	}

	pxy.mu.Lock()
	if pxy.isClosed {
		pxy.mu.Unlock()
		_ = workConn.Close()
		return
	}
	old := pxy.workConn
	current := &udpWorkConn{conn: workConn, done: make(chan struct{})}
	pxy.workConn = current
	pxy.mu.Unlock()
	if old != nil {
		old.stop()
	}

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

	isCloseError := func(err error) bool {
		select {
		case <-current.done:
			return true
		default:
			return errors.Is(err, net.ErrClosed)
		}
	}

	workConnReaderFn := func() {
		var lastRefresh time.Time
		for {
			if time.Since(lastRefresh) >= udpDeadlineRefresh {
				lastRefresh = time.Now()
				_ = payloadConn.SetReadDeadline(lastRefresh.Add(udpReadTimeout))
				select {
				case <-current.done:
					return
				default:
				}
			}
			var pktLen int
			enqueued, err := pxy.readQ.Enqueue(current.done, func(dst *msg.UDPPacket) (bool, error) {
				rawMsg, err := payloadConn.ReadUDPMsg(dst)
				if err != nil {
					return false, err
				}
				switch m := rawMsg.(type) {
				case *msg.Ping:
					if xl.IsTraceEnabled() {
						xl.Tracef("udp work conn get ping message")
					}
				case *msg.UDPPacket:
					if m != dst {
						*dst = *m
					}
					pktLen = len(dst.Content)
					if xl.IsTraceEnabled() {
						xl.Tracef("get udp message from workConn, len: %d", pktLen)
					}
					return true, nil
				}
				return false, nil
			})
			if err != nil {
				if !isCloseError(err) && !errors.Is(err, io.EOF) {
					xl.Warnf("read from workConn for udp error: %v", err)
				}
				return
			}
			if enqueued {
				addPending(&pendingOut, int64(pktLen), flushOut)
			} else {
				select {
				case <-current.done:
					return
				default:
				}
			}
		}
	}

	workConnSenderFn := func() {
		defer current.stop()
		writer.OnFlush = func(n int64) { addPending(&pendingIn, n, flushIn) }
		writePacket := func(pkt *msg.UDPPacket) error {
			if xl.IsTraceEnabled() {
				xl.Tracef("send message to udp workConn, len: %d", len(pkt.Content))
			}
			return payloadConn.WriteMsg(pkt)
		}
		for {
			ok, err := pxy.sendQ.ConsumeBatch(current.done, udp.DefaultMaxBatchPackets, func(pkts []*msg.UDPPacket) error {
				return writer.WriteBatch(pkts, writePacket)
			})
			if err != nil && !isCloseError(err) {
				xl.Warnf("write to workConn for udp error: %v", err)
			}
			if !ok || err != nil {
				return
			}
		}
	}

	// Drain both counters after the reader and sender have stopped.
	var sender sync.WaitGroup
	sender.Go(workConnSenderFn)
	workConnReaderFn()
	current.stop()
	sender.Wait()
	stopFlush()
	xl.Debugf("udp work connection closed")
}

func (pxy *UDPProxy) Close() {
	pxy.mu.Lock()
	defer pxy.mu.Unlock()
	if !pxy.isClosed {
		pxy.isClosed = true

		pxy.BaseProxy.Close()
		if pxy.workConn != nil {
			pxy.workConn.stop()
		}
		pxy.udpConn.Close()
		pxy.rc.UDPPortManager.Release(pxy.realBindPort)
	}
}

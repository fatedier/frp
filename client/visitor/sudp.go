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

package visitor

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/udp"
	"github.com/fatedier/frp/pkg/util/xlog"
)

const (
	sudpReadTimeout     = 60 * time.Second
	sudpDeadlineRefresh = 10 * time.Second
	sudpMinBackoff      = time.Second
	sudpMaxBackoff      = 10 * time.Second
)

type SUDPVisitor struct {
	*BaseVisitor

	checkCloseCh chan struct{}
	// udpConn is the listener of udp packet
	udpConn      *net.UDPConn
	readQ, sendQ *udp.PacketQueue

	cfg *v1.SUDPVisitorConfig
}

// SUDP Run start listen a udp port
func (sv *SUDPVisitor) Run() (err error) {
	xl := xlog.FromContextSafe(sv.ctx)

	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(sv.cfg.BindAddr, strconv.Itoa(sv.cfg.BindPort)))
	if err != nil {
		return fmt.Errorf("sudp ResolveUDPAddr error: %v", err)
	}

	sv.udpConn, err = net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("listen udp port %s error: %v", addr.String(), err)
	}

	// The listener and worker stop independently. Neither closes the packet queues.
	sv.sendQ = udp.NewPacketQueue(1024)
	sv.readQ = udp.NewPacketQueue(1024)

	xl.Infof("sudp start to work, listen on %s", addr)

	go sv.dispatcher()
	go udp.ForwardUserConnQueue(sv.udpConn, sv.readQ, sv.sendQ, int(sv.clientCfg.UDPPacketSize))

	return
}

func (sv *SUDPVisitor) dispatcher() {
	xl := xlog.FromContextSafe(sv.ctx)
	defer xl.Debugf("frpc sudp visitor proxy is closed")

	backoff := sudpMinBackoff
	for {
		ok, err := sv.sendQ.Consume(sv.checkCloseCh, func(firstPacket *msg.UDPPacket) error {
			// A queued packet and shutdown can become ready together.
			select {
			case <-sv.checkCloseCh:
				return net.ErrClosed
			default:
			}
			visitorConn, err := sv.getNewVisitorConn()
			if err != nil {
				return err
			}
			sv.worker(visitorConn, firstPacket)
			return nil
		})
		if !ok {
			return
		}
		if err == nil {
			backoff = sudpMinBackoff
			continue
		}
		// Consume has returned the failed dial's packet before we wait.
		if !sv.isCloseError(err, nil) {
			xl.Warnf("newVisitorConn to frps error: %v, try to reconnect", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-sv.checkCloseCh:
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(2*backoff, sudpMaxBackoff)
	}
}

func (sv *SUDPVisitor) isCloseError(err error, done <-chan struct{}) bool {
	select {
	case <-sv.checkCloseCh:
		return true
	case <-done:
		return true
	default:
		return errors.Is(err, net.ErrClosed)
	}
}

func (sv *SUDPVisitor) worker(workConn net.Conn, firstPacket *msg.UDPPacket) {
	// The visitor may have closed while the dial was in progress.
	select {
	case <-sv.checkCloseCh:
		_ = workConn.Close()
		return
	default:
	}
	xl := xlog.FromContextSafe(sv.ctx)
	xl.Debugf("starting sudp proxy worker")
	writer := udp.NewCoalesceWriter(workConn)
	payloadRW, err := msg.NewUDPPacketReadWriter(writer, sv.clientCfg.Transport.WireProtocol, udpPacketCodecFromHelper(sv.helper))
	if err != nil {
		xl.Errorf("create SUDP packet read writer: %v", err)
		_ = workConn.Close()
		return
	}
	payloadConn := msg.NewConn(workConn, payloadRW)

	done := make(chan struct{})
	stop := sync.OnceFunc(func() {
		close(done)
		_ = payloadConn.Close()
		_ = payloadConn.SetDeadline(time.Unix(1, 0))
	})

	// udp service -> frpc -> frps -> frpc visitor -> user
	workConnReaderFn := func() {
		defer stop()
		var lastRefresh time.Time
		for {
			if time.Since(lastRefresh) >= sudpDeadlineRefresh {
				lastRefresh = time.Now()
				_ = payloadConn.SetReadDeadline(lastRefresh.Add(sudpReadTimeout))
				select {
				case <-done:
					return
				default:
				}
			}
			enqueued, err := sv.readQ.Enqueue(done, func(dst *msg.UDPPacket) (bool, error) {
				rawMsg, err := payloadConn.ReadUDPMsg(dst)
				if err != nil {
					return false, err
				}
				switch m := rawMsg.(type) {
				case *msg.Ping:
					if xl.IsTraceEnabled() {
						xl.Tracef("frpc visitor get ping message from frpc")
					}
				case *msg.UDPPacket:
					if m != dst {
						*dst = *m
					}
					if xl.IsTraceEnabled() {
						xl.Tracef("frpc visitor get udp packet from workConn, len: %d", len(dst.Content))
					}
					return true, nil
				}
				return false, nil
			})
			if err != nil {
				if !sv.isCloseError(err, done) && !errors.Is(err, io.EOF) {
					xl.Warnf("read from workconn for user udp conn error: %v", err)
				}
				return
			}
			if !enqueued {
				select {
				case <-done:
					return
				default:
				}
			}
		}
	}

	// udp service <- frpc <- frps <- frpc visitor <- user
	workConnSenderFn := func() {
		defer stop()
		writePacket := func(pkt *msg.UDPPacket) error {
			if xl.IsTraceEnabled() {
				xl.Tracef("send udp packet to workConn, len: %d", len(pkt.Content))
			}
			return payloadConn.WriteMsg(pkt)
		}
		onBatch := func(pkts []*msg.UDPPacket) error {
			return writer.WriteBatch(pkts, writePacket)
		}
		var err error
		if firstPacket != nil {
			err = writePacket(firstPacket)
		}
		for err == nil {
			var ok bool
			ok, err = sv.sendQ.ConsumeBatch(done, udp.DefaultMaxBatchPackets, onBatch)
			if !ok {
				return
			}
		}
		if !sv.isCloseError(err, done) {
			xl.Warnf("write to workconn for user udp conn error: %v", err)
		}
	}

	var wg sync.WaitGroup
	wg.Go(workConnReaderFn)
	wg.Go(workConnSenderFn)
	select {
	case <-sv.checkCloseCh:
		stop()
	case <-done:
	}
	wg.Wait()
	xl.Debugf("sudp worker is closed")
}

func (sv *SUDPVisitor) getNewVisitorConn() (net.Conn, error) {
	rawConn, err := sv.dialRawVisitorConn(sv.cfg.GetBaseConfig())
	if err != nil {
		return nil, err
	}
	conn, err := sv.wrapVisitorConn(rawConn, sv.cfg.GetBaseConfig())
	if err != nil {
		rawConn.Close()
		return nil, err
	}
	return conn, nil
}

func (sv *SUDPVisitor) Close() {
	sv.mu.Lock()
	defer sv.mu.Unlock()

	select {
	case <-sv.checkCloseCh:
		return
	default:
		close(sv.checkCloseCh)
	}
	sv.BaseVisitor.Close()
	if sv.udpConn != nil {
		sv.udpConn.Close()
	}
}

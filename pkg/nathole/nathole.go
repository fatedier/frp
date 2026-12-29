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

package nathole

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fatedier/golib/pool"
	"golang.org/x/net/ipv4"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/xlog"
)

var (
	// mode 0: simple detect mode, usually for both EasyNAT or HardNAT & EasyNAT(Public Network)
	// a. receiver sends detect message with low TTL
	// b. sender sends normal detect message to receiver
	// c. receiver receives detect message and sends back a message to sender
	//
	// mode 1: For HardNAT & EasyNAT, send detect messages to multiple guessed ports.
	// Usually applicable to scenarios where port changes are regular.
	// Most of the steps are the same as mode 0, but EasyNAT is fixed as the receiver and will send detect messages
	// with low TTL to multiple guessed ports of the sender.
	//
	// mode 2: For HardNAT & EasyNAT, ports changes are not regular.
	// a. HardNAT machine will listen on multiple ports and send detect messages with low TTL to EasyNAT machine
	// b. EasyNAT machine will send detect messages to random ports of HardNAT machine.
	//
	// mode 3: For HardNAT & HardNAT, both changes in the ports are regular.
	// Most of the steps are the same as mode 1, but the sender also needs to send detect messages to multiple guessed
	// ports of the receiver.
	//
	// mode 4: For HardNAT & HardNAT, one of the changes in the ports is regular.
	// Regular port changes are usually on the sender side.
	// a. Receiver listens on multiple ports and sends detect messages with low TTL to the sender's guessed range ports.
	// b. Sender sends detect messages to random ports of the receiver.
	SupportedModes = []int{DetectMode0, DetectMode1, DetectMode2, DetectMode3, DetectMode4}
	SupportedRoles = []string{DetectRoleSender, DetectRoleReceiver}

	DetectMode0        = 0
	DetectMode1        = 1
	DetectMode2        = 2
	DetectMode3        = 3
	DetectMode4        = 4
	DetectRoleSender   = "sender"
	DetectRoleReceiver = "receiver"
)

// PrepareOptions defines options for NAT traversal preparation
type PrepareOptions struct {
	// DisableAssistedAddrs disables the use of local network interfaces
	// for assisted connections during NAT traversal
	DisableAssistedAddrs bool
}

type PrepareResult struct {
	Addrs         []string
	AssistedAddrs []string
	ListenConn    *net.UDPConn
	NatType       string
	Behavior      string
}

// PreCheck is used to check if the proxy is ready for penetration.
// Call this function before calling Prepare to avoid unnecessary preparation work.
func PreCheck(
	ctx context.Context, transporter transport.MessageTransporter,
	proxyName string, timeout time.Duration,
) error {
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var natHoleRespMsg *msg.NatHoleResp
	transactionID := NewTransactionID()
	m, err := transporter.Do(timeoutCtx, &msg.NatHoleVisitor{
		TransactionID: transactionID,
		ProxyName:     proxyName,
		PreCheck:      true,
	}, transactionID, msg.TypeNameNatHoleResp)
	if err != nil {
		return fmt.Errorf("get natHoleRespMsg error: %v", err)
	}
	mm, ok := m.(*msg.NatHoleResp)
	if !ok {
		return fmt.Errorf("get natHoleRespMsg error: invalid message type")
	}
	natHoleRespMsg = mm

	if natHoleRespMsg.Error != "" {
		return fmt.Errorf("%s", natHoleRespMsg.Error)
	}
	return nil
}

// Prepare is used to do some preparation work before penetration.
func Prepare(stunServers []string, opts PrepareOptions) (*PrepareResult, error) {
	// discover for Nat type
	addrs, localAddr, err := Discover(stunServers, "")
	if err != nil {
		return nil, fmt.Errorf("discover error: %v", err)
	}
	if len(addrs) < 2 {
		return nil, fmt.Errorf("discover error: not enough addresses")
	}

	localIPs, _ := ListLocalIPsForNatHole(10)
	natFeature, err := ClassifyNATFeature(addrs, localIPs)
	if err != nil {
		return nil, fmt.Errorf("classify nat feature error: %v", err)
	}

	laddr, err := net.ResolveUDPAddr("udp4", localAddr.String())
	if err != nil {
		return nil, fmt.Errorf("resolve local udp addr error: %v", err)
	}
	listenConn, err := net.ListenUDP("udp4", laddr)
	if err != nil {
		return nil, fmt.Errorf("listen local udp addr error: %v", err)
	}

	// Apply NAT traversal options
	var assistedAddrs []string
	if !opts.DisableAssistedAddrs {
		assistedAddrs = make([]string, 0, len(localIPs))
		for _, ip := range localIPs {
			assistedAddrs = append(assistedAddrs, net.JoinHostPort(ip, strconv.Itoa(laddr.Port)))
		}
	}
	return &PrepareResult{
		Addrs:         addrs,
		AssistedAddrs: assistedAddrs,
		ListenConn:    listenConn,
		NatType:       natFeature.NatType,
		Behavior:      natFeature.Behavior,
	}, nil
}

// ExchangeInfo is used to exchange information between client and visitor.
// 1. Send input message to server by msgTransporter.
// 2. Server will gather information from client and visitor and analyze it. Then send back a NatHoleResp message to them to tell them how to do next.
// 3. Receive NatHoleResp message from server.
func ExchangeInfo(
	ctx context.Context, transporter transport.MessageTransporter,
	laneKey string, m msg.Message, timeout time.Duration,
) (*msg.NatHoleResp, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var natHoleRespMsg *msg.NatHoleResp
	m, err := transporter.Do(timeoutCtx, m, laneKey, msg.TypeNameNatHoleResp)
	if err != nil {
		return nil, fmt.Errorf("get natHoleRespMsg error: %v", err)
	}
	mm, ok := m.(*msg.NatHoleResp)
	if !ok {
		return nil, fmt.Errorf("get natHoleRespMsg error: invalid message type")
	}
	natHoleRespMsg = mm

	if natHoleRespMsg.Error != "" {
		return nil, fmt.Errorf("natHoleRespMsg get error info: %s", natHoleRespMsg.Error)
	}
	if len(natHoleRespMsg.CandidateAddrs) == 0 {
		return nil, fmt.Errorf("natHoleRespMsg get empty candidate addresses")
	}
	return natHoleRespMsg, nil
}

var listenRandomUDP = func() (*net.UDPConn, error) {
	return net.ListenUDP("udp4", nil)
}

// MakeHole is used to make a NAT hole between client and visitor.
// On failure the caller retains listenConn. On success only the winning socket stays open.
func MakeHole(
	ctx context.Context, listenConn *net.UDPConn, m *msg.NatHoleResp, key []byte,
) (winner *net.UDPConn, remote *net.UDPAddr, err error) {
	xl := xlog.FromContextSafe(ctx)
	listenConns := []*net.UDPConn{listenConn}
	workCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		// Interrupt pending probe and reply writes before joining the workers.
		for _, conn := range listenConns {
			_ = conn.SetWriteDeadline(time.Now())
		}
		wg.Wait()

		retained := winner
		if retained == nil {
			retained = listenConn
		}
		_ = retained.SetReadDeadline(time.Time{})
		_ = retained.SetWriteDeadline(time.Time{})
		for _, conn := range listenConns {
			if conn != retained {
				_ = conn.Close()
			}
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	behavior := m.DetectBehavior
	var detectAddrs []string
	if behavior.Role == DetectRoleSender {
		if behavior.SendDelayMs > 0 && !sleepWithContext(ctx, time.Duration(behavior.SendDelayMs)*time.Millisecond) {
			return nil, nil, ctx.Err()
		}
		detectAddrs = m.AssistedAddrs
		detectAddrs = append(detectAddrs, m.CandidateAddrs...)
	} else {
		if len(behavior.CandidatePorts) == 0 {
			detectAddrs = m.CandidateAddrs
		}
		for range behavior.ListenRandomPorts {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			tmpConn, err := listenRandomUDP()
			if err != nil {
				xl.Warnf("listen random udp addr error: %v", err)
				continue
			}
			listenConns = append(listenConns, tmpConn)
		}
	}

	transactionID := NewTransactionID()
	send := func(conn *net.UDPConn, addr string) {
		if err := sendSidMessage(ctx, conn, m.Sid, transactionID, addr, key, behavior.TTL); err != nil {
			xl.Tracef("send sid message from %s to %s error: %v", conn.LocalAddr(), addr, err)
		}
	}
	detectAddrs = slices.Compact(detectAddrs)
	ips := slices.Compact(parseIPs(m.CandidateAddrs))
	hasRangeTargets := len(ips) > 0 && slices.ContainsFunc(behavior.CandidatePorts, func(p msg.PortsRange) bool {
		return p.From <= p.To
	})
	if len(detectAddrs) > 0 || hasRangeTargets {
		for _, conn := range listenConns {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			withConnTTL(ctx, conn, behavior.TTL, func() {
				for _, addr := range detectAddrs {
					if ctx.Err() != nil {
						return
					}
					send(conn, addr)
				}
				if hasRangeTargets {
					sendSidMessageToRangePorts(ctx, ips, behavior.CandidatePorts, func(addr string) {
						send(conn, addr)
					})
				}
			})
		}
	}

	timeout := 5 * time.Second
	if behavior.ReadTimeoutMs > 0 {
		timeout = time.Duration(behavior.ReadTimeoutMs) * time.Millisecond
	}

	type result struct {
		lConn *net.UDPConn
		raddr *net.UDPAddr
	}
	resultCh := make(chan result, 1)
	for _, conn := range listenConns {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var writeMu *sync.Mutex
		if behavior.SendRandomPorts > 0 && len(ips) > 0 {
			// A receiver must not reply while a random probe has lowered the socket TTL.
			if behavior.Role != DetectRoleSender && behavior.TTL > 0 {
				writeMu = new(sync.Mutex)
			}
			wg.Go(func() {
				sendSidMessageToRandomPorts(workCtx, ips, behavior.SendRandomPorts, func(addr string) {
					if writeMu != nil {
						writeMu.Lock()
						defer writeMu.Unlock()
					}
					withConnTTL(workCtx, conn, behavior.TTL, func() { send(conn, addr) })
				})
			})
		}
		if len(listenConns) == 1 {
			raddr, err := waitDetectMessage(workCtx, conn, m.Sid, key, timeout, behavior.Role, writeMu)
			if err != nil {
				return nil, nil, fmt.Errorf("wait detect message error: %w", err)
			}
			return conn, raddr, nil
		}
		wg.Go(func() {
			addr, err := waitDetectMessage(workCtx, conn, m.Sid, key, timeout, behavior.Role, writeMu)
			if err != nil {
				return
			}
			select {
			case resultCh <- result{lConn: conn, raddr: addr}:
			default:
			}
		})
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-resultCh:
		return result.lConn, result.raddr, nil
	case <-timer.C:
		return nil, nil, fmt.Errorf("wait detect message timeout")
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("wait detect message canceled")
	}
}

func waitDetectMessage(
	ctx context.Context, conn *net.UDPConn, sid string, key []byte,
	timeout time.Duration, role string, writeMu *sync.Mutex,
) (*net.UDPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	_ = conn.SetReadDeadline(deadline)
	afterFuncDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(afterFuncDone)
		_ = conn.SetReadDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-afterFuncDone
		}
		_ = conn.SetReadDeadline(time.Time{})
	}()

	xl := xlog.FromContextSafe(ctx)
	buf := pool.GetBuf(1024)
	defer pool.PutBuf(buf)
	for {
		n, raddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		xl.Debugf("get udp message local %s, from %s", conn.LocalAddr(), raddr)
		var m msg.NatHoleSid
		if err := DecodeMessageInto(buf[:n], key, &m); err != nil {
			xl.Debugf("decode sid message error: %v", err)
			continue
		}

		if m.Sid != sid {
			xl.Debugf("get sid message with wrong sid: %s, expect: %s", m.Sid, sid)
			continue
		}

		if !m.Response {
			// only wait for response messages if we are a sender
			if role == DetectRoleSender {
				continue
			}

			m.Response = true
			buf2, err := EncodeMessage(&m, key)
			if err != nil {
				xl.Warnf("encode sid message error: %v", err)
				continue
			}
			if writeMu != nil {
				writeMu.Lock()
				_, _ = conn.WriteToUDP(buf2, raddr)
				writeMu.Unlock()
			} else {
				_, _ = conn.WriteToUDP(buf2, raddr)
			}
		}
		return raddr, nil
	}
}

func sendSidMessage(
	ctx context.Context, conn *net.UDPConn,
	sid string, transactionID string, addr string, key []byte, ttl int,
) error {
	xl := xlog.FromContextSafe(ctx)
	if xl.IsTraceEnabled() {
		ttlStr := ""
		if ttl > 0 {
			ttlStr = fmt.Sprintf(" with ttl %d", ttl)
		}
		xl.Tracef("send sid message from %s to %s%s", conn.LocalAddr(), addr, ttlStr)
	}
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return err
	}
	if transactionID == "" {
		transactionID = NewTransactionID()
	}
	m := &msg.NatHoleSid{
		TransactionID: transactionID,
		Sid:           sid,
		Response:      false,
		Nonce:         strings.Repeat("0", rand.IntN(20)),
	}
	buf, err := EncodeMessage(m, key)
	if err != nil {
		return err
	}
	_, err = conn.WriteToUDP(buf, raddr)
	return err
}

func withConnTTL(ctx context.Context, conn *net.UDPConn, ttl int, send func()) {
	if ttl > 0 {
		xl := xlog.FromContextSafe(ctx)
		uConn := ipv4.NewConn(conn)
		original, err := uConn.TTL()
		if err != nil {
			xl.Tracef("get ttl error %v", err)
			return
		}
		xl.Tracef("original ttl %d", original)
		if err := uConn.SetTTL(ttl); err != nil {
			xl.Tracef("set ttl error %v", err)
		} else {
			defer func() {
				_ = uConn.SetTTL(original)
			}()
		}
	}
	send()
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func sendSidMessageToRangePorts(ctx context.Context, ips []string, ports []msg.PortsRange, send func(string)) {
	for _, ip := range ips {
		for _, portsRange := range ports {
			for i := portsRange.From; i <= portsRange.To; i++ {
				if ctx.Err() != nil {
					return
				}
				send(net.JoinHostPort(ip, strconv.Itoa(i)))
				if !sleepWithContext(ctx, 2*time.Millisecond) {
					return
				}
			}
		}
	}
}

var nextRandomPort = func(used sets.Set[int]) int {
	for range 10 {
		port := rand.IntN(65535-1024) + 1024
		if !used.Has(port) {
			used.Insert(port)
			return port
		}
	}
	return 0
}

func sendSidMessageToRandomPorts(ctx context.Context, ips []string, count int, send func(string)) {
	used := sets.New[int]()
	for range count {
		if ctx.Err() != nil {
			return
		}
		port := nextRandomPort(used)
		if port == 0 {
			continue
		}
		for _, ip := range ips {
			if ctx.Err() != nil {
				return
			}
			send(net.JoinHostPort(ip, strconv.Itoa(port)))
			if !sleepWithContext(ctx, 15*time.Millisecond) {
				return
			}
		}
	}
}

func parseIPs(addrs []string) []string {
	var ips []string
	for _, addr := range addrs {
		if ip, _, err := net.SplitHostPort(addr); err == nil {
			ips = append(ips, ip)
		}
	}
	return ips
}

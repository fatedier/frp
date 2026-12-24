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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	libio "github.com/fatedier/golib/io"
	fmux "github.com/fatedier/yamux"
	quic "github.com/quic-go/quic-go"
	"golang.org/x/time/rate"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/naming"
	"github.com/fatedier/frp/pkg/nathole"
	"github.com/fatedier/frp/pkg/transport"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/pkg/util/xlog"
)

var ErrNoTunnelSession = errors.New("no tunnel session")

type XTCPVisitor struct {
	*BaseVisitor
	session       TunnelSession
	startTunnelCh chan struct{}
	retryLimiter  *rate.Limiter
	cancel        context.CancelFunc

	cfg *v1.XTCPVisitorConfig
}

func (sv *XTCPVisitor) Run() (err error) {
	sv.ctx, sv.cancel = context.WithCancel(sv.ctx)

	if sv.cfg.Protocol == "kcp" {
		sv.session = NewKCPTunnelSession()
	} else {
		sv.session = NewQUICTunnelSession(sv.clientCfg)
	}

	if sv.cfg.BindPort > 0 {
		sv.l, err = net.Listen("tcp", net.JoinHostPort(sv.cfg.BindAddr, strconv.Itoa(sv.cfg.BindPort)))
		if err != nil {
			return
		}
		go sv.acceptLoop(sv.l, "xtcp local", sv.handleConn)
	}

	go sv.acceptLoop(sv.internalLn, "xtcp internal", sv.handleConn)
	go sv.processTunnelStartEvents()
	if sv.cfg.KeepTunnelOpen {
		sv.retryLimiter = rate.NewLimiter(rate.Every(time.Hour/time.Duration(sv.cfg.MaxRetriesAnHour)), sv.cfg.MaxRetriesAnHour)
		go sv.keepTunnelOpenWorker()
	}

	if sv.plugin != nil {
		sv.plugin.Start()
	}
	return
}

func (sv *XTCPVisitor) Close() {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	sv.BaseVisitor.Close()
	if sv.cancel != nil {
		sv.cancel()
	}
	if sv.session != nil {
		sv.session.Close()
	}
}

func (sv *XTCPVisitor) processTunnelStartEvents() {
	for {
		select {
		case <-sv.ctx.Done():
			return
		case <-sv.startTunnelCh:
		}

		start := time.Now()
		sv.makeNatHole()
		if sv.ctx.Err() != nil {
			return
		}

		// Space the start of consecutive attempts at least 10 seconds apart.
		if remaining := 10*time.Second - time.Since(start); remaining > 0 {
			timer := time.NewTimer(remaining)
			select {
			case <-sv.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func (sv *XTCPVisitor) keepTunnelOpenWorker() {
	xl := xlog.FromContextSafe(sv.ctx)
	ticker := time.NewTicker(time.Duration(sv.cfg.MinRetryInterval) * time.Second)
	defer ticker.Stop()

	select {
	case <-sv.ctx.Done():
		return
	case sv.startTunnelCh <- struct{}{}:
	}
	for {
		select {
		case <-sv.ctx.Done():
			return
		case <-ticker.C:
		}
		if sv.session.IsAlive() {
			xl.Debugf("keepTunnelOpenWorker check success")
			continue
		}
		// Request a rebuild now, then throttle subsequent retries.
		select {
		case sv.startTunnelCh <- struct{}{}:
		default:
		}
		if err := sv.retryLimiter.Wait(sv.ctx); err != nil {
			return
		}
	}
}

func (sv *XTCPVisitor) handleConn(userConn net.Conn) {
	xl := xlog.FromContextSafe(sv.ctx)
	isConnTransferred := false
	var tunnelErr error
	defer func() {
		if !isConnTransferred {
			// If there was an error and connection supports CloseWithError, use it
			if tunnelErr != nil {
				if eConn, ok := userConn.(interface{ CloseWithError(error) error }); ok {
					_ = eConn.CloseWithError(tunnelErr)
					return
				}
			}
			userConn.Close()
		}
	}()

	xl.Debugf("get a new xtcp user connection")

	// Open a tunnel connection to the server. If there is already a successful hole-punching connection,
	// it will be reused. Otherwise, it will block and wait for a successful hole-punching connection until timeout.
	ctx := sv.ctx
	if sv.cfg.FallbackTo != "" {
		timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(sv.cfg.FallbackTimeoutMs)*time.Millisecond)
		defer cancel()
		ctx = timeoutCtx
	}
	tunnelConn, err := sv.openTunnel(ctx)
	if err != nil {
		xl.Errorf("open tunnel error: %v", err)
		tunnelErr = err

		// no fallback, just return
		if sv.cfg.FallbackTo == "" {
			return
		}

		xl.Debugf("try to transfer connection to visitor: %s", sv.cfg.FallbackTo)
		if err := sv.helper.TransferConn(sv.cfg.FallbackTo, userConn); err != nil {
			xl.Errorf("transfer connection to visitor %s error: %v", sv.cfg.FallbackTo, err)
			return
		}
		isConnTransferred = true
		return
	}

	muxConn, err := sv.wrapVisitorConn(tunnelConn, sv.cfg.GetBaseConfig())
	if err != nil {
		xl.Errorf("%v", err)
		tunnelConn.Close()
		tunnelErr = err
		return
	}
	defer muxConn.Close()

	_, _, errs := libio.Join(userConn, muxConn)
	xl.Debugf("join connections closed")
	if len(errs) > 0 {
		xl.Tracef("join connections errors: %v", errs)
	}
}

// openTunnel will open a tunnel connection to the target server.
func (sv *XTCPVisitor) openTunnel(ctx context.Context) (net.Conn, error) {
	xl := xlog.FromContextSafe(sv.ctx)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	for sv.ctx.Err() == nil && ctx.Err() == nil {
		// Subscribe before OpenConn so a concurrent Init can't be missed.
		changed := sv.session.Changed()
		if changed == nil {
			break
		}
		conn, err := sv.getTunnelConn(ctx)
		if err == nil {
			return conn, nil
		}
		if sv.ctx.Err() != nil || ctx.Err() != nil {
			break
		}

		// Keep a start request pending during an attempt and its cooldown.
		// A failed handle already signaled a change when it was detached.
		var start chan<- struct{}
		if errors.Is(err, ErrNoTunnelSession) {
			start = sv.startTunnelCh
		} else {
			xl.Warnf("get tunnel connection error: %v", err)
		}
		select {
		case <-sv.ctx.Done():
		case <-ctx.Done():
		case <-changed:
		case start <- struct{}{}:
		}
	}
	if err := sv.ctx.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("open tunnel timeout")
		}
		return nil, err
	}
	return nil, net.ErrClosed
}

func (sv *XTCPVisitor) getTunnelConn(ctx context.Context) (net.Conn, error) {
	conn, err := sv.session.OpenConn(ctx)
	if err == nil || sv.ctx.Err() != nil {
		return conn, err
	}

	_, reset := err.(*tunnelResetError)
	if reset || (errors.Is(err, ErrNoTunnelSession) && ctx.Err() == nil) {
		select {
		case sv.startTunnelCh <- struct{}{}:
		default:
		}
	}
	return nil, err
}

// 0. PreCheck
// 1. Prepare
// 2. ExchangeInfo
// 3. MakeNATHole
// 4. Create a tunnel session using an underlying UDP connection.
func (sv *XTCPVisitor) makeNatHole() {
	xl := xlog.FromContextSafe(sv.ctx)
	targetProxyName := naming.BuildTargetServerProxyName(sv.clientCfg.User, sv.cfg.ServerUser, sv.cfg.ServerName)
	xl.Tracef("makeNatHole start")
	if err := nathole.PreCheck(sv.ctx, sv.helper.MsgTransporter(), targetProxyName, 5*time.Second); err != nil {
		xl.Warnf("nathole precheck error: %v", err)
		return
	}

	xl.Tracef("nathole prepare start")

	// Prepare NAT traversal options
	var opts nathole.PrepareOptions
	if sv.cfg.NatTraversal != nil && sv.cfg.NatTraversal.DisableAssistedAddrs {
		opts.DisableAssistedAddrs = true
	}

	prepareResult, err := nathole.Prepare([]string{sv.clientCfg.NatHoleSTUNServer}, opts)
	if err != nil {
		xl.Warnf("nathole prepare error: %v", err)
		return
	}

	xl.Infof("nathole prepare success, nat type: %s, behavior: %s, addresses: %v, assistedAddresses: %v",
		prepareResult.NatType, prepareResult.Behavior, prepareResult.Addrs, prepareResult.AssistedAddrs)

	listenConn := prepareResult.ListenConn

	// send NatHoleVisitor to server
	now := time.Now().Unix()
	transactionID := nathole.NewTransactionID()
	natHoleVisitorMsg := &msg.NatHoleVisitor{
		TransactionID: transactionID,
		ProxyName:     targetProxyName,
		Protocol:      sv.cfg.Protocol,
		SignKey:       util.GetAuthKey(sv.cfg.SecretKey, now),
		Timestamp:     now,
		MappedAddrs:   prepareResult.Addrs,
		AssistedAddrs: prepareResult.AssistedAddrs,
	}

	xl.Tracef("nathole exchange info start")
	natHoleRespMsg, err := nathole.ExchangeInfo(sv.ctx, sv.helper.MsgTransporter(), transactionID, natHoleVisitorMsg, 5*time.Second)
	if err != nil {
		listenConn.Close()
		xl.Warnf("nathole exchange info error: %v", err)
		return
	}

	xl.Infof("get natHoleRespMsg, sid [%s], protocol [%s], candidate address %v, assisted address %v, detectBehavior: %+v",
		natHoleRespMsg.Sid, natHoleRespMsg.Protocol, natHoleRespMsg.CandidateAddrs,
		natHoleRespMsg.AssistedAddrs, natHoleRespMsg.DetectBehavior)

	newListenConn, raddr, err := nathole.MakeHole(sv.ctx, listenConn, natHoleRespMsg, []byte(sv.cfg.SecretKey))
	if err != nil {
		listenConn.Close()
		xl.Warnf("make hole error: %v", err)
		return
	}
	listenConn = newListenConn
	xl.Infof("establishing nat hole connection successful, sid [%s], remoteAddr [%s]", natHoleRespMsg.Sid, raddr)

	if err := sv.session.Init(sv.ctx, listenConn, raddr); err != nil {
		xl.Warnf("init tunnel session error: %v", err)
		return
	}
}

type TunnelSession interface {
	// Init takes ownership of listenConn even on failure.
	Init(ctx context.Context, listenConn *net.UDPConn, raddr *net.UDPAddr) error
	// Changed returns a channel closed on the next handle change, or nil after Close.
	Changed() <-chan struct{}
	// IsAlive releases a disconnected tunnel without preventing a later Init.
	IsAlive() bool
	OpenConn(context.Context) (net.Conn, error)
	Close()
}

// A handle owns one multiplexed connection and its UDP socket.
type tunnelHandle interface {
	open(context.Context) (net.Conn, error)
	isClosed() bool
	close()
}

type tunnelState struct {
	mu      sync.RWMutex
	current tunnelHandle
	changed chan struct{}
	closed  bool
}

func (s *tunnelState) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil && !s.closed {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *tunnelState) setCurrentLocked(h tunnelHandle) {
	s.current = h
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *tunnelState) publish(ctx context.Context, next tunnelHandle) error {
	s.mu.Lock()
	err := ctx.Err()
	if s.closed {
		err = net.ErrClosed
	}
	discard := next
	if err == nil {
		discard = s.current
		s.setCurrentLocked(next)
	}
	s.mu.Unlock()

	if discard != nil {
		discard.close()
	}
	return err
}

func (s *tunnelState) IsAlive() bool {
	for {
		s.mu.RLock()
		h := s.current
		s.mu.RUnlock()
		if h == nil {
			return false
		}
		if !h.isClosed() {
			return true
		}
		if s.retire(h) {
			return false
		}
		// A concurrent Init may have published a healthy replacement.
	}
}

// Only the caller that detached a failed handle should request a rebuild.
type tunnelResetError struct{ error }

func (e *tunnelResetError) Unwrap() error { return e.error }

func (s *tunnelState) OpenConn(ctx context.Context) (net.Conn, error) {
	s.mu.RLock()
	h := s.current
	s.mu.RUnlock()
	if h == nil {
		return nil, ErrNoTunnelSession
	}

	conn, err := h.open(ctx)
	if err == nil || (ctx.Err() != nil && !h.isClosed()) {
		return conn, err
	}

	if s.retire(h) {
		return nil, &tunnelResetError{err}
	}
	return nil, err
}

// Only the caller that detaches the current handle owns its cleanup.
func (s *tunnelState) retire(h tunnelHandle) bool {
	s.mu.Lock()
	if s.current != h {
		s.mu.Unlock()
		return false
	}
	s.setCurrentLocked(nil)
	s.mu.Unlock()
	h.close()
	return true
}

func (s *tunnelState) Close() {
	s.mu.Lock()
	s.closed = true
	h := s.current
	s.setCurrentLocked(nil)
	s.mu.Unlock()
	if h != nil {
		h.close()
	}
}

type KCPTunnelSession struct {
	tunnelState
}

type kcpTunnelHandle struct {
	session *fmux.Session
	lConn   *net.UDPConn
}

func NewKCPTunnelSession() TunnelSession {
	return &KCPTunnelSession{}
}

func newXTCPYamuxConfig() *fmux.Config {
	return netpkg.NewYamuxConfig(10*time.Second, io.Discard)
}

func (ks *KCPTunnelSession) Init(ctx context.Context, listenConn *net.UDPConn, raddr *net.UDPAddr) error {
	listenConn.Close()
	laddr, _ := net.ResolveUDPAddr("udp", listenConn.LocalAddr().String())
	lConn, err := net.DialUDP("udp", laddr, raddr)
	if err != nil {
		return fmt.Errorf("dial udp error: %v", err)
	}
	remote, err := netpkg.NewKCPConnFromUDP(lConn, true, raddr.String())
	if err != nil {
		lConn.Close()
		return fmt.Errorf("create kcp connection from udp connection error: %v", err)
	}

	session, err := fmux.Client(remote, newXTCPYamuxConfig())
	if err != nil {
		remote.Close()
		lConn.Close()
		return fmt.Errorf("initial client session error: %v", err)
	}
	return ks.publish(ctx, &kcpTunnelHandle{session: session, lConn: lConn})
}

func (h *kcpTunnelHandle) open(ctx context.Context) (net.Conn, error) {
	// yamux.Open cannot be canceled once it starts.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return h.session.Open()
}

func (h *kcpTunnelHandle) isClosed() bool { return h.session.IsClosed() }

func (h *kcpTunnelHandle) close() {
	_ = h.session.Close()
	_ = h.lConn.Close()
}

type QUICTunnelSession struct {
	tunnelState
	clientCfg *v1.ClientCommonConfig
}

type quicTunnelHandle struct {
	session    *quic.Conn
	listenConn *net.UDPConn
}

func NewQUICTunnelSession(clientCfg *v1.ClientCommonConfig) TunnelSession {
	return &QUICTunnelSession{
		clientCfg: clientCfg,
	}
}

func (qs *QUICTunnelSession) Init(ctx context.Context, listenConn *net.UDPConn, raddr *net.UDPAddr) error {
	tlsConfig, err := transport.NewClientTLSConfig("", "", "", raddr.String())
	if err != nil {
		listenConn.Close()
		return fmt.Errorf("create tls config error: %v", err)
	}
	tlsConfig.NextProtos = []string{"frp"}
	dialCtx := ctx
	cfg := &quic.Config{}
	if qs.clientCfg != nil {
		if timeout := qs.clientCfg.Transport.DialServerTimeout; timeout > 0 {
			var cancel context.CancelFunc
			dialCtx, cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
			defer cancel()
		}
		opts := qs.clientCfg.Transport.QUIC
		cfg.MaxIdleTimeout = time.Duration(opts.MaxIdleTimeout) * time.Second
		cfg.MaxIncomingStreams = int64(opts.MaxIncomingStreams)
		cfg.KeepAlivePeriod = time.Duration(opts.KeepalivePeriod) * time.Second
	}
	quicConn, err := quic.Dial(dialCtx, listenConn, raddr, tlsConfig, cfg)
	if err != nil {
		// quic.Dial leaves a caller-supplied UDP socket open.
		listenConn.Close()
		return fmt.Errorf("dial quic error: %w", err)
	}
	return qs.publish(ctx, &quicTunnelHandle{session: quicConn, listenConn: listenConn})
}

func (h *quicTunnelHandle) open(ctx context.Context) (net.Conn, error) {
	stream, err := h.session.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return netpkg.QuicStreamToNetConn(stream, h.session), nil
}

func (h *quicTunnelHandle) isClosed() bool { return h.session.Context().Err() != nil }

func (h *quicTunnelHandle) close() {
	_ = h.session.CloseWithError(0, "")
	_ = h.listenConn.Close()
}

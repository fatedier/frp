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

package client

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	libnet "github.com/fatedier/golib/net"
	fmux "github.com/fatedier/yamux"
	quic "github.com/quic-go/quic-go"
	"github.com/samber/lo"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/wire"
	"github.com/fatedier/frp/pkg/transport"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
)

// Connector is an interface for establishing connections to the server.
type Connector interface {
	Open() error
	Connect() (net.Conn, error)
	Close() error
}

type MessageConnector interface {
	Connect() (*msg.Conn, error)
	Close() error
}

type messageConnector struct {
	connector    Connector
	wireProtocol string
	writeTimeout time.Duration
}

func newMessageConnector(connector Connector, wireProtocol string, writeTimeout time.Duration) *messageConnector {
	return &messageConnector{
		connector:    connector,
		wireProtocol: wireProtocol,
		writeTimeout: writeTimeout,
	}
}

func withWriteDeadline(conn net.Conn, timeout time.Duration, write func() error) error {
	if timeout > 0 {
		_ = conn.SetWriteDeadline(time.Now().Add(timeout))
		defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
	}
	return write()
}

func (c *messageConnector) Connect() (*msg.Conn, error) {
	conn, err := c.connector.Connect()
	if err != nil {
		return nil, err
	}
	if c.wireProtocol == wire.ProtocolV2 {
		err = withWriteDeadline(conn, c.writeTimeout, func() error {
			return wire.WriteMagic(conn)
		})
		if err != nil {
			conn.Close()
			return nil, err
		}
	}
	return msg.NewConn(conn, msg.NewReadWriter(conn, c.wireProtocol)), nil
}

func (c *messageConnector) Close() error {
	return c.connector.Close()
}

func NewConnector(ctx context.Context, cfg *v1.ClientCommonConfig) Connector {
	if strings.EqualFold(cfg.Transport.Protocol, "quic") {
		return &quicConnector{ctx: ctx, cfg: cfg, listenUDP: listenSingleStackUDP}
	}
	return &defaultConnectorImpl{
		ctx: ctx,
		cfg: cfg,
	}
}

type defaultConnectorImpl struct {
	ctx context.Context
	cfg *v1.ClientCommonConfig

	tlsMu           sync.Mutex
	cachedTLSConfig *tls.Config

	muxSession *fmux.Session
	closeOnce  sync.Once
}

func (c *defaultConnectorImpl) yamuxConfig() *fmux.Config {
	interval := time.Duration(c.cfg.Transport.TCPMuxKeepaliveInterval) * time.Second
	return netpkg.NewYamuxConfig(interval, xlog.NewTraceWriter(xlog.FromContextSafe(c.ctx)))
}

// Open establishes a shared yamux session when TCPMux is enabled.
func (c *defaultConnectorImpl) Open() error {
	if !lo.FromPtr(c.cfg.Transport.TCPMux) {
		return nil
	}

	conn, err := c.realConnect()
	if err != nil {
		return err
	}

	session, err := fmux.Client(conn, c.yamuxConfig())
	if err != nil {
		conn.Close()
		return err
	}
	c.muxSession = session
	return nil
}

// Connect returns a stream from the underlying connection, or a new TCP connection if TCPMux isn't enabled.
func (c *defaultConnectorImpl) Connect() (net.Conn, error) {
	if c.muxSession != nil {
		stream, err := c.muxSession.OpenStream()
		if err != nil {
			return nil, err
		}
		return stream, nil
	}

	return c.realConnect()
}

func (c *defaultConnectorImpl) tlsConfig() (*tls.Config, error) {
	cfg := c.cfg.Transport.TLS
	if !lo.FromPtr(cfg.Enable) && c.cfg.Transport.Protocol != "wss" {
		return nil, nil
	}

	c.tlsMu.Lock()
	defer c.tlsMu.Unlock()
	if c.cachedTLSConfig != nil {
		return c.cachedTLSConfig, nil
	}

	serverName := cfg.ServerName
	if serverName == "" {
		serverName = c.cfg.ServerAddr
	}
	config, err := transport.NewClientTLSConfigWithSystemCA(cfg.CertFile, cfg.KeyFile, cfg.TrustedCaFile, serverName, cfg.UseSystemCa)
	if err != nil {
		return nil, err
	}
	config.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	c.cachedTLSConfig = config
	return config, nil
}

func (c *defaultConnectorImpl) realConnect() (net.Conn, error) {
	xl := xlog.FromContextSafe(c.ctx)
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		xl.Warnf("fail to build tls configuration, err: %v", err)
		return nil, err
	}

	proxyType, addr, auth, err := libnet.ParseProxyURL(c.cfg.Transport.ProxyURL)
	if err != nil {
		xl.Errorf("fail to parse proxy url")
		return nil, err
	}
	dialOptions := []libnet.DialOption{}
	protocol := c.cfg.Transport.Protocol
	switch protocol {
	case "websocket":
		protocol = "tcp"
		dialOptions = append(dialOptions, libnet.WithAfterHook(libnet.AfterHook{Hook: netpkg.DialHookWebsocket(protocol, "")}))
		dialOptions = append(dialOptions, libnet.WithAfterHook(libnet.AfterHook{
			Hook: netpkg.DialHookCustomTLSHeadByte(tlsConfig != nil, lo.FromPtr(c.cfg.Transport.TLS.DisableCustomTLSFirstByte)),
		}))
		dialOptions = append(dialOptions, libnet.WithTLSConfig(tlsConfig))
	case "wss":
		protocol = "tcp"
		dialOptions = append(dialOptions, libnet.WithTLSConfigAndPriority(100, tlsConfig))
		// Make sure that if it is wss, the websocket hook is executed after the tls hook.
		dialOptions = append(dialOptions, libnet.WithAfterHook(libnet.AfterHook{Hook: netpkg.DialHookWebsocket(protocol, tlsConfig.ServerName), Priority: 110}))
	default:
		dialOptions = append(dialOptions, libnet.WithAfterHook(libnet.AfterHook{
			Hook: netpkg.DialHookCustomTLSHeadByte(tlsConfig != nil, lo.FromPtr(c.cfg.Transport.TLS.DisableCustomTLSFirstByte)),
		}))
		dialOptions = append(dialOptions, libnet.WithTLSConfig(tlsConfig))
	}

	if c.cfg.Transport.ConnectServerLocalIP != "" {
		dialOptions = append(dialOptions, libnet.WithLocalAddr(c.cfg.Transport.ConnectServerLocalIP))
	}
	dialOptions = append(dialOptions,
		libnet.WithProtocol(protocol),
		libnet.WithTimeout(time.Duration(c.cfg.Transport.DialServerTimeout)*time.Second),
		libnet.WithKeepAlive(time.Duration(c.cfg.Transport.DialServerKeepAlive)*time.Second),
		libnet.WithProxy(proxyType, addr),
		libnet.WithProxyAuth(auth),
	)
	conn, err := libnet.DialContext(
		c.ctx,
		net.JoinHostPort(c.cfg.ServerAddr, strconv.Itoa(c.cfg.ServerPort)),
		dialOptions...,
	)
	return conn, err
}

func (c *defaultConnectorImpl) Close() error {
	c.closeOnce.Do(func() {
		if c.muxSession != nil {
			_ = c.muxSession.Close()
		}
	})
	return nil
}

type quicConnector struct {
	ctx       context.Context
	cfg       *v1.ClientCommonConfig
	resolver  *net.Resolver
	listenUDP func(*net.UDPAddr) (*net.UDPConn, error)

	mu          sync.Mutex
	closed      bool
	nextDialID  uint64
	dialCancels map[uint64]context.CancelFunc
	conn        *quic.Conn
	transport   *quic.Transport
	closeOnce   sync.Once
}

func (c *quicConnector) Open() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	if c.conn != nil && c.conn.Context().Err() == nil {
		c.mu.Unlock()
		return nil
	}
	staleConn, staleTr := c.conn, c.transport
	c.conn, c.transport = nil, nil
	var dialCtx context.Context
	var dialCancel context.CancelFunc
	if timeout := time.Duration(c.cfg.Transport.DialServerTimeout) * time.Second; timeout > 0 {
		dialCtx, dialCancel = context.WithTimeout(c.ctx, timeout)
	} else {
		dialCtx, dialCancel = context.WithCancel(c.ctx)
	}
	if c.dialCancels == nil {
		c.dialCancels = make(map[uint64]context.CancelFunc)
	}
	id := c.nextDialID
	c.nextDialID++
	c.dialCancels[id] = dialCancel
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.dialCancels, id)
		c.mu.Unlock()
		dialCancel()
	}()

	closeQUIC(staleConn, staleTr)
	conn, tr, err := c.dial(dialCtx)
	if err != nil {
		return err
	}
	return c.publish(conn, tr)
}

func (c *quicConnector) resolveUDPAddr(dialCtx context.Context) (*net.UDPAddr, error) {
	if c.cfg.ServerPort < 0 || c.cfg.ServerPort > 65535 {
		return nil, &net.AddrError{Err: "invalid port", Addr: strconv.Itoa(c.cfg.ServerPort)}
	}
	if c.cfg.ServerAddr == "" {
		return &net.UDPAddr{Port: c.cfg.ServerPort}, nil
	}
	resolver := c.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupIPAddr(dialCtx, c.cfg.ServerAddr)
	if err != nil {
		if ctxErr := dialCtx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if len(ips) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: c.cfg.ServerAddr, IsNotFound: true}
	}
	// Preserve net.ResolveUDPAddr's preference for IPv4 when both families are available.
	selected := ips[0]
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			selected = ip
			break
		}
	}
	return &net.UDPAddr{IP: selected.IP, Port: c.cfg.ServerPort, Zone: selected.Zone}, nil
}

func (c *quicConnector) dial(dialCtx context.Context) (*quic.Conn, *quic.Transport, error) {
	udpAddr, err := c.resolveUDPAddr(dialCtx)
	if err != nil {
		return nil, nil, err
	}
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		xlog.FromContextSafe(c.ctx).Warnf("fail to build tls configuration, err: %v", err)
		return nil, nil, err
	}
	tlsConfig.NextProtos = []string{"frp"}

	if err := dialCtx.Err(); err != nil {
		return nil, nil, err
	}
	udpConn, err := c.listenUDP(udpAddr)
	if err != nil {
		return nil, nil, err
	}
	tr := &quic.Transport{Conn: udpConn}
	quicCfg := &quic.Config{
		MaxIdleTimeout:     time.Duration(c.cfg.Transport.QUIC.MaxIdleTimeout) * time.Second,
		MaxIncomingStreams: int64(c.cfg.Transport.QUIC.MaxIncomingStreams),
		KeepAlivePeriod:    time.Duration(c.cfg.Transport.QUIC.KeepalivePeriod) * time.Second,
	}
	conn, err := tr.Dial(dialCtx, udpAddr, tlsConfig, quicCfg)
	if err != nil {
		closeQUIC(nil, tr)
		return nil, nil, err
	}
	return conn, tr, nil
}

// publish keeps the dial result unless the connector is closed or already has a live connection.
func (c *quicConnector) publish(conn *quic.Conn, tr *quic.Transport) error {
	c.mu.Lock()
	closed := c.closed
	if !closed && (c.conn == nil || c.conn.Context().Err() != nil) {
		staleConn, staleTr := c.conn, c.transport
		c.conn, c.transport = conn, tr
		c.mu.Unlock()
		closeQUIC(staleConn, staleTr)
		return nil
	}
	c.mu.Unlock()

	closeQUIC(conn, tr)
	if closed {
		return net.ErrClosed
	}
	return nil
}

func (c *quicConnector) tlsConfig() (*tls.Config, error) {
	cfg := c.cfg.Transport.TLS
	serverName := cfg.ServerName
	if serverName == "" {
		serverName = c.cfg.ServerAddr
	}
	if !lo.FromPtr(cfg.Enable) {
		return transport.NewClientTLSConfig("", "", "", serverName)
	}
	return transport.NewClientTLSConfigWithSystemCA(cfg.CertFile, cfg.KeyFile, cfg.TrustedCaFile, serverName, cfg.UseSystemCa)
}

// Match the resolved address family to avoid a dual-stack UDP socket.
func listenSingleStackUDP(udpAddr *net.UDPAddr) (*net.UDPConn, error) {
	if udpAddr.IP.To4() != nil {
		return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	}
	return net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified})
}

func (c *quicConnector) Connect() (net.Conn, error) {
	c.mu.Lock()
	conn, closed := c.conn, c.closed
	c.mu.Unlock()
	if closed || conn == nil {
		return nil, net.ErrClosed
	}

	streamCtx := c.ctx
	if timeout := time.Duration(c.cfg.Transport.DialServerTimeout) * time.Second; timeout > 0 {
		var cancel context.CancelFunc
		streamCtx, cancel = context.WithTimeout(c.ctx, timeout)
		defer cancel()
	}
	// CloseWithError unblocks streams waiting for peer credit.
	stream, err := conn.OpenStreamSync(streamCtx)
	if err != nil {
		return nil, err
	}
	return netpkg.QuicStreamToNetConn(stream, conn), nil
}

func (c *quicConnector) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		conn, tr := c.conn, c.transport
		c.conn, c.transport = nil, nil
		dialCancels := c.dialCancels
		c.dialCancels = nil
		c.mu.Unlock()

		for _, cancel := range dialCancels {
			cancel()
		}
		closeQUIC(conn, tr)
	})
	return nil
}

func closeQUIC(conn *quic.Conn, tr *quic.Transport) {
	if conn != nil {
		_ = conn.CloseWithError(0, "")
	}
	if tr != nil {
		_ = tr.Close()
		// The transport leaves a caller-supplied socket open.
		_ = tr.Conn.Close()
	}
}

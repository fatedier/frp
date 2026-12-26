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
	"context"
	"crypto/cipher"
	"fmt"
	"io"
	"net"
	"reflect"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	fmux "github.com/fatedier/yamux"
	"github.com/quic-go/quic-go"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/naming"
	"github.com/fatedier/frp/pkg/nathole"
	"github.com/fatedier/frp/pkg/transport"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

var xtcpQUICAcceptMinTimeout = 30 * time.Second

func init() {
	RegisterProxyFactory(reflect.TypeFor[*v1.XTCPProxyConfig](), NewXTCPProxy)
}

type XTCPProxy struct {
	*BaseProxy

	cfg         *v1.XTCPProxyConfig
	secretBlock cipher.Block
}

func NewXTCPProxy(baseProxy *BaseProxy, cfg v1.ProxyConfigurer) Proxy {
	unwrapped, ok := cfg.(*v1.XTCPProxyConfig)
	if !ok {
		return nil
	}
	return &XTCPProxy{
		BaseProxy: baseProxy,
		cfg:       unwrapped,
	}
}

func (pxy *XTCPProxy) Run() error {
	if pxy.cfg.Transport.UseEncryption && pxy.secretBlock == nil {
		block, err := libcrypto.NewBlock([]byte(pxy.cfg.Secretkey))
		if err != nil {
			return fmt.Errorf("derive xtcp secret block: %w", err)
		}
		pxy.secretBlock = block
	}
	return pxy.BaseProxy.Run()
}

// XTCP streams connect directly to the visitor and use the proxy secret.
func (pxy *XTCPProxy) handleStream(conn net.Conn, m *msg.StartWorkConn) {
	pxy.HandleTCPWorkConnection(conn, m, pxy.secretBlock)
}

func (pxy *XTCPProxy) InWorkConn(conn net.Conn, startWorkConnMsg *msg.StartWorkConn) {
	xl := pxy.xl
	defer conn.Close()
	natHoleSidMsg, err := readNatHoleSid(conn, pxy.clientCfg.Transport.WireProtocol)
	if err != nil {
		xl.Errorf("xtcp read from workConn error: %v", err)
		return
	}

	xl.Tracef("nathole prepare start")

	// Prepare NAT traversal options
	var opts nathole.PrepareOptions
	if pxy.cfg.NatTraversal != nil && pxy.cfg.NatTraversal.DisableAssistedAddrs {
		opts.DisableAssistedAddrs = true
	}

	prepareResult, err := nathole.Prepare([]string{pxy.clientCfg.NatHoleSTUNServer}, opts)
	if err != nil {
		xl.Warnf("nathole prepare error: %v", err)
		return
	}

	xl.Debugf("nathole prepare success, nat type: %s, behavior: %s, addresses: %v, assistedAddresses: %v",
		prepareResult.NatType, prepareResult.Behavior, prepareResult.Addrs, prepareResult.AssistedAddrs)
	defer prepareResult.ListenConn.Close()

	// send NatHoleClient msg to server
	transactionID := nathole.NewTransactionID()
	natHoleClientMsg := &msg.NatHoleClient{
		TransactionID: transactionID,
		ProxyName:     naming.AddUserPrefix(pxy.clientCfg.User, pxy.cfg.Name),
		Sid:           natHoleSidMsg.Sid,
		MappedAddrs:   prepareResult.Addrs,
		AssistedAddrs: prepareResult.AssistedAddrs,
	}

	xl.Tracef("nathole exchange info start")
	natHoleRespMsg, err := nathole.ExchangeInfo(pxy.ctx, pxy.msgTransporter, transactionID, natHoleClientMsg, 5*time.Second)
	if err != nil {
		xl.Warnf("nathole exchange info error: %v", err)
		return
	}

	xl.Debugf("get natHoleRespMsg, sid [%s], protocol [%s], candidate address %v, assisted address %v, detectBehavior: %+v",
		natHoleRespMsg.Sid, natHoleRespMsg.Protocol, natHoleRespMsg.CandidateAddrs,
		natHoleRespMsg.AssistedAddrs, natHoleRespMsg.DetectBehavior)

	listenConn := prepareResult.ListenConn
	newListenConn, raddr, err := nathole.MakeHole(pxy.ctx, listenConn, natHoleRespMsg, []byte(pxy.cfg.Secretkey))
	if err != nil {
		listenConn.Close()
		xl.Warnf("make hole error: %v", err)
		_ = pxy.msgTransporter.Send(&msg.NatHoleReport{
			Sid:     natHoleRespMsg.Sid,
			Success: false,
		})
		return
	}
	listenConn = newListenConn
	xl.Infof("establishing nat hole connection successful, sid [%s], remoteAddr [%s]", natHoleRespMsg.Sid, raddr)

	_ = pxy.msgTransporter.Send(&msg.NatHoleReport{
		Sid:     natHoleRespMsg.Sid,
		Success: true,
	})

	if natHoleRespMsg.Protocol == "kcp" {
		pxy.listenByKCP(listenConn, raddr, startWorkConnMsg)
		return
	}

	// default is quic
	_ = pxy.listenByQUIC(listenConn, raddr, startWorkConnMsg)
}

func readNatHoleSid(conn net.Conn, wireProtocol string) (*msg.NatHoleSid, error) {
	workMsgConn := msg.NewConn(conn, msg.NewReadWriter(conn, wireProtocol))
	var natHoleSidMsg msg.NatHoleSid
	if err := workMsgConn.ReadMsgInto(&natHoleSidMsg); err != nil {
		return nil, err
	}
	return &natHoleSidMsg, nil
}

func newXTCPYamuxConfig() *fmux.Config {
	return netpkg.NewYamuxConfig(10*time.Second, io.Discard)
}

func (pxy *XTCPProxy) listenByKCP(listenConn *net.UDPConn, raddr *net.UDPAddr, startWorkConnMsg *msg.StartWorkConn) {
	xl := pxy.xl
	listenConn.Close()
	laddr, _ := net.ResolveUDPAddr("udp", listenConn.LocalAddr().String())
	lConn, err := net.DialUDP("udp", laddr, raddr)
	if err != nil {
		xl.Warnf("dial udp error: %v", err)
		return
	}
	defer lConn.Close()

	remote, err := netpkg.NewKCPConnFromUDP(lConn, true, raddr.String())
	if err != nil {
		xl.Warnf("create kcp connection from udp connection error: %v", err)
		return
	}

	session, err := fmux.Server(remote, newXTCPYamuxConfig())
	if err != nil {
		xl.Errorf("create mux session error: %v", err)
		return
	}
	defer session.Close()

	for {
		muxConn, err := session.Accept()
		if err != nil {
			xl.Debugf("accept connection error: %v", err)
			return
		}
		go pxy.handleStream(muxConn, startWorkConnMsg)
	}
}

func (pxy *XTCPProxy) quicAcceptTimeout() time.Duration {
	if pxy.clientCfg == nil {
		return xtcpQUICAcceptMinTimeout
	}
	return max(xtcpQUICAcceptMinTimeout, time.Duration(pxy.clientCfg.Transport.DialServerTimeout)*time.Second)
}

func (pxy *XTCPProxy) listenByQUIC(listenConn *net.UDPConn, raddr *net.UDPAddr, startWorkConnMsg *msg.StartWorkConn) error {
	xl := pxy.xl
	defer listenConn.Close()

	tlsConfig, err := transport.NewServerTLSConfig("", "", "")
	if err != nil {
		xl.Warnf("create tls config error: %v", err)
		return err
	}
	tlsConfig.NextProtos = []string{"frp"}
	quicCfg := &quic.Config{}
	if pxy.clientCfg != nil {
		opts := pxy.clientCfg.Transport.QUIC
		quicCfg.MaxIdleTimeout = time.Duration(opts.MaxIdleTimeout) * time.Second
		quicCfg.MaxIncomingStreams = int64(opts.MaxIncomingStreams)
		quicCfg.KeepAlivePeriod = time.Duration(opts.KeepalivePeriod) * time.Second
	}
	quicListener, err := quic.Listen(listenConn, tlsConfig, quicCfg)
	if err != nil {
		xl.Warnf("listen quic error: %v", err)
		return err
	}
	defer quicListener.Close()

	// only accept one connection from raddr
	acceptCtx, cancel := context.WithTimeout(pxy.ctx, pxy.quicAcceptTimeout())
	c, err := quicListener.Accept(acceptCtx)
	cancel()
	if err != nil {
		xl.Errorf("quic accept connection error: %v", err)
		return err
	}
	if !sameUDPAddr(c.RemoteAddr(), raddr) {
		remote := c.RemoteAddr()
		_ = c.CloseWithError(0, "unexpected remote address")
		err = fmt.Errorf("quic connection from unexpected address %v, expected %v", remote, raddr)
		xl.Warnf("%v", err)
		return err
	}
	for {
		stream, err := c.AcceptStream(pxy.ctx)
		if err != nil {
			xl.Debugf("quic accept stream error: %v", err)
			_ = c.CloseWithError(0, "")
			return nil
		}
		go pxy.handleStream(netpkg.QuicStreamToNetConn(stream, c), startWorkConnMsg)
	}
}

// sameUDPAddr reports whether remote matches the expected UDP address. The IP
// addresses are compared in a representation-independent way, so an IPv4
// address and its IPv4-mapped IPv6 form are treated as equal.
func sameUDPAddr(remote net.Addr, expected *net.UDPAddr) bool {
	if expected == nil {
		return false
	}
	remoteUDP, ok := remote.(*net.UDPAddr)
	if !ok || remoteUDP == nil {
		return false
	}
	return remoteUDP.IP.Equal(expected.IP) && remoteUDP.Port == expected.Port
}

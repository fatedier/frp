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

package proxy

import (
	"context"
	"crypto/cipher"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"sync"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	libnet "github.com/fatedier/golib/net"
	"golang.org/x/time/rate"

	"github.com/fatedier/frp/pkg/config/types"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/limit"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
	"github.com/fatedier/frp/pkg/vnet"
)

var proxyFactoryRegistry = map[reflect.Type]func(*BaseProxy, v1.ProxyConfigurer) Proxy{}

func RegisterProxyFactory(proxyConfType reflect.Type, factory func(*BaseProxy, v1.ProxyConfigurer) Proxy) {
	proxyFactoryRegistry[proxyConfType] = factory
}

// Proxy defines how to handle work connections for different proxy type.
type Proxy interface {
	Run() error
	// InWorkConn accept work connections registered to server.
	InWorkConn(net.Conn, *msg.StartWorkConn)
	SetInWorkConnCallback(func(*v1.ProxyBaseConfig, net.Conn, *msg.StartWorkConn) /* continue */ bool)
	Close()
}

func NewProxy(
	ctx context.Context,
	pxyConf v1.ProxyConfigurer,
	clientCfg *v1.ClientCommonConfig,
	encryptionKey []byte,
	msgTransporter transport.MessageTransporter,
	vnetController *vnet.Controller,
	udpPacketCodec string,
) Proxy {
	return newProxy(ctx, pxyConf, clientCfg, encryptionKey, nil, msgTransporter, vnetController, udpPacketCodec)
}

func newProxy(
	ctx context.Context,
	pxyConf v1.ProxyConfigurer,
	clientCfg *v1.ClientCommonConfig,
	encryptionKey []byte,
	encryptionBlock cipher.Block,
	msgTransporter transport.MessageTransporter,
	vnetController *vnet.Controller,
	udpPacketCodec string,
) Proxy {
	var limiter *rate.Limiter
	limitBytes := pxyConf.GetBaseConfig().Transport.BandwidthLimit.Bytes()
	if limitBytes > 0 && pxyConf.GetBaseConfig().Transport.BandwidthLimitMode == types.BandwidthLimitModeClient {
		limiter = limit.NewBandwidthLimiter(limitBytes)
	}

	baseProxy := BaseProxy{
		baseCfg:         pxyConf.GetBaseConfig(),
		clientCfg:       clientCfg,
		encryptionKey:   encryptionKey,
		encryptionBlock: encryptionBlock,
		limiter:         limiter,
		msgTransporter:  msgTransporter,
		vnetController:  vnetController,
		xl:              xlog.FromContextSafe(ctx),
		ctx:             ctx,
		udpPacketCodec:  udpPacketCodec,
	}

	factory := proxyFactoryRegistry[reflect.TypeOf(pxyConf)]
	if factory == nil {
		return nil
	}
	return factory(&baseProxy, pxyConf)
}

type BaseProxy struct {
	baseCfg         *v1.ProxyBaseConfig
	clientCfg       *v1.ClientCommonConfig
	encryptionKey   []byte
	encryptionBlock cipher.Block
	msgTransporter  transport.MessageTransporter
	vnetController  *vnet.Controller
	limiter         *rate.Limiter
	// proxyPlugin is used to handle connections instead of dialing to local service.
	// It's only validate for TCP protocol now.
	proxyPlugin        plugin.Plugin
	inWorkConnCallback func(*v1.ProxyBaseConfig, net.Conn, *msg.StartWorkConn) /* continue */ bool

	mu             sync.RWMutex
	xl             *xlog.Logger
	ctx            context.Context
	udpPacketCodec string
}

// Direct callers can provide just a key. The service already supplies a shared block.
func (pxy *BaseProxy) initEncryption() error {
	if pxy.baseCfg.Transport.UseEncryption && pxy.encryptionBlock == nil {
		block, err := libcrypto.NewBlock(pxy.encryptionKey)
		if err != nil {
			return fmt.Errorf("derive proxy encryption block: %w", err)
		}
		pxy.encryptionBlock = block
	}
	return nil
}

func (pxy *BaseProxy) Run() error {
	if err := pxy.initEncryption(); err != nil {
		return err
	}
	if pxy.baseCfg.Plugin.Type != "" && pxy.proxyPlugin == nil {
		p, err := plugin.Create(pxy.baseCfg.Plugin.Type, plugin.PluginContext{
			Name:           pxy.baseCfg.Name,
			VnetController: pxy.vnetController,
		}, pxy.baseCfg.Plugin.ClientPluginOptions)
		if err != nil {
			return err
		}
		pxy.proxyPlugin = p
	}
	return nil
}

// getPlugin is accessed while the owning Wrapper holds its lifecycle lock.
func (pxy *BaseProxy) getPlugin() plugin.Plugin { return pxy.proxyPlugin }

func (pxy *BaseProxy) Close() {
	if pxy.proxyPlugin != nil {
		pxy.proxyPlugin.Close()
	}
}

// The client limits bytes on the wire, below encryption and compression.
func (pxy *BaseProxy) wrapWorkConn(conn net.Conn, block cipher.Block) (net.Conn, error) {
	wrapped := limit.NewConn(conn, pxy.limiter)
	if pxy.baseCfg.Transport.UseEncryption {
		encrypted, err := netpkg.WithEncryptionBlockConn(wrapped, block)
		if err != nil {
			_ = wrapped.Close()
			return nil, fmt.Errorf("create encryption stream error: %w", err)
		}
		wrapped = encrypted
	}
	if pxy.baseCfg.Transport.UseCompression {
		wrapped = netpkg.WithCompressionConn(wrapped)
	}
	return wrapped, nil
}

func (pxy *BaseProxy) SetInWorkConnCallback(cb func(*v1.ProxyBaseConfig, net.Conn, *msg.StartWorkConn) bool) {
	pxy.inWorkConnCallback = cb
}

func (pxy *BaseProxy) InWorkConn(conn net.Conn, m *msg.StartWorkConn) {
	if pxy.inWorkConnCallback != nil {
		if !pxy.inWorkConnCallback(pxy.baseCfg, conn, m) {
			return
		}
	}
	pxy.HandleTCPWorkConnection(conn, m, pxy.encryptionBlock)
}

func resolveWorkConnTCPAddr(host string, port uint16, needAddr bool) (*net.TCPAddr, error) {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		if !needAddr {
			return nil, nil
		}
		// Match ResolveTCPAddr's 16-byte IP representation even for plain IPv4.
		ip := addr.As16()
		return &net.TCPAddr{IP: ip[:], Port: int(port)}, nil
	}
	return net.ResolveTCPAddr("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
}

// Common handler for tcp work connections.
func (pxy *BaseProxy) HandleTCPWorkConnection(workConn net.Conn, m *msg.StartWorkConn, block cipher.Block) {
	xl := pxy.xl
	baseCfg := pxy.baseCfg

	xl.Tracef("handle tcp work connection, useEncryption: %t, useCompression: %t",
		baseCfg.Transport.UseEncryption, baseCfg.Transport.UseCompression)

	var srcAddr, dstAddr *net.TCPAddr
	if m.SrcAddr != "" && m.SrcPort != 0 {
		if m.DstAddr == "" {
			m.DstAddr = "127.0.0.1"
		}
		needAddr := pxy.proxyPlugin != nil || baseCfg.Transport.ProxyProtocolVersion != ""
		var err error
		srcAddr, err = resolveWorkConnTCPAddr(m.SrcAddr, m.SrcPort, needAddr)
		if err != nil {
			xl.Warnf("resolve source address [%s] error: %v", m.SrcAddr, err)
			_ = workConn.Close()
			return
		}
		dstAddr, err = resolveWorkConnTCPAddr(m.DstAddr, m.DstPort, needAddr)
		if err != nil {
			xl.Warnf("resolve destination address [%s] error: %v", m.DstAddr, err)
			_ = workConn.Close()
			return
		}
	}

	remote, err := pxy.wrapWorkConn(workConn, block)
	if err != nil {
		xl.Errorf("wrap work connection: %v", err)
		return
	}

	// check if we need to send proxy protocol info
	var connInfo plugin.ConnectionInfo
	if m.SrcAddr != "" && m.SrcPort != 0 {
		connInfo.SrcAddr = srcAddr
		connInfo.DstAddr = dstAddr
	}

	if baseCfg.Transport.ProxyProtocolVersion != "" && m.SrcAddr != "" && m.SrcPort != 0 {
		header := netpkg.BuildProxyProtocolHeaderStruct(connInfo.SrcAddr, connInfo.DstAddr, baseCfg.Transport.ProxyProtocolVersion)
		connInfo.ProxyProtocolHeader = header
	}

	if pxy.proxyPlugin != nil {
		// The plugin owns the connection and may retain it after Handle returns.
		connInfo.Conn = remote
		xl.Debugf("handle by plugin: %s", pxy.proxyPlugin.Name())
		pxy.proxyPlugin.Handle(pxy.ctx, &connInfo)
		xl.Debugf("handle by plugin finished")
		return
	}

	defer remote.Close()

	localConn, err := libnet.Dial(
		net.JoinHostPort(baseCfg.LocalIP, strconv.Itoa(baseCfg.LocalPort)),
		libnet.WithTimeout(10*time.Second),
	)
	if err != nil {
		xl.Warnf("connect to local service [%s:%d] error: %v", baseCfg.LocalIP, baseCfg.LocalPort, err)
		return
	}

	if xl.IsDebugEnabled() {
		xl.Debugf("join connections, localConn(l[%s] r[%s]) workConn(l[%s] r[%s])", localConn.LocalAddr().String(),
			localConn.RemoteAddr().String(), workConn.LocalAddr().String(), workConn.RemoteAddr().String())
	}

	if connInfo.ProxyProtocolHeader != nil {
		if _, err := connInfo.ProxyProtocolHeader.WriteTo(localConn); err != nil {
			localConn.Close()
			xl.Warnf("write proxy protocol header to local conn error: %v", err)
			return
		}
	}

	_, _, errs := libio.Join(localConn, remote)
	xl.Debugf("join connections closed")
	if len(errs) > 0 {
		xl.Tracef("join connections errors: %v", errs)
	}
}

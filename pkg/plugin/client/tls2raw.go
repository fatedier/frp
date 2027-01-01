// Copyright 2024 The frp Authors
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

package client

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/transport"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
)

func init() {
	Register(v1.PluginTLS2Raw, NewTLS2RawPlugin)
}

type TLS2RawPlugin struct {
	opts *v1.TLS2RawPluginOptions

	tlsConfig *tls.Config
	dialer    net.Dialer
}

func NewTLS2RawPlugin(_ PluginContext, options v1.ClientPluginOptions) (Plugin, error) {
	opts := options.(*v1.TLS2RawPluginOptions)

	p := &TLS2RawPlugin{
		opts:   opts,
		dialer: net.Dialer{Timeout: 30 * time.Second},
	}

	tlsConfig, err := transport.NewServerTLSConfig(p.opts.CrtPath, p.opts.KeyPath, "")
	if err != nil {
		return nil, err
	}
	p.tlsConfig = tlsConfig
	return p, nil
}

func (p *TLS2RawPlugin) Handle(ctx context.Context, connInfo *ConnectionInfo) {
	xl := xlog.FromContextSafe(ctx)

	tlsConn := tls.Server(connInfo.Conn, p.tlsConfig)

	handshakeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := tlsConn.HandshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		xl.Warnf("tls handshake error: %v", err)
		tlsConn.Close()
		return
	}
	rawConn, err := p.dialer.DialContext(ctx, "tcp", p.opts.LocalAddr)
	if err != nil {
		xl.Warnf("dial to local addr error: %v", err)
		tlsConn.Close()
		return
	}

	if connInfo.ProxyProtocolHeader != nil {
		if _, err := connInfo.ProxyProtocolHeader.WriteTo(rawConn); err != nil {
			xl.Warnf("tls2raw write proxy protocol header to local conn error: %v", err)
			rawConn.Close()
			tlsConn.Close()
			return
		}
	}

	netpkg.Join(tlsConn, rawConn)
}

func (p *TLS2RawPlugin) Name() string {
	return v1.PluginTLS2Raw
}

func (p *TLS2RawPlugin) Close() error {
	return nil
}

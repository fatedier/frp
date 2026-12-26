// Copyright 2026 The frp Authors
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
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	fmux "github.com/fatedier/yamux"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
	"github.com/fatedier/frp/pkg/proto/wire"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

type xtcpStreamPlugin struct{ conn net.Conn }

func (p *xtcpStreamPlugin) Name() string { return "xtcp-stream" }
func (p *xtcpStreamPlugin) Close() error { return p.conn.Close() }
func (p *xtcpStreamPlugin) Handle(_ context.Context, info *plugin.ConnectionInfo) {
	p.conn = info.Conn
}

func TestXTCPStreamUsesSecretBlock(t *testing.T) {
	serverKey := []byte("server-key")
	cfg := &v1.XTCPProxyConfig{Secretkey: "visitor-secret"}
	cfg.Transport.UseEncryption = true
	pxy := NewProxy(t.Context(), cfg, &v1.ClientCommonConfig{}, serverKey, nil, nil, "").(*XTCPProxy)
	require.NoError(t, pxy.Run())
	require.NotNil(t, pxy.encryptionBlock)
	require.NotNil(t, pxy.secretBlock)
	require.NotSame(t, pxy.encryptionBlock, pxy.secretBlock)

	var buf bytes.Buffer
	raw := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&buf, &buf, nil), nil)
	capture := &xtcpStreamPlugin{}
	pxy.proxyPlugin = capture
	pxy.handleStream(raw, &msg.StartWorkConn{})
	require.NotNil(t, capture.conn)
	defer pxy.Close()

	peer, err := netpkg.WithEncryptionConn(raw, []byte(cfg.Secretkey))
	require.NoError(t, err)
	_, err = io.WriteString(peer, "visitor request")
	require.NoError(t, err)
	request := make([]byte, len("visitor request"))
	_, err = io.ReadFull(capture.conn, request)
	require.NoError(t, err)
	require.Equal(t, "visitor request", string(request))

	_, err = capture.conn.Write(request)
	require.NoError(t, err)
	// CFB with the wrong key yields different plaintext without a read error.
	wrong, err := libcrypto.Decode(bytes.Clone(buf.Bytes()), serverKey)
	require.NoError(t, err)
	require.NotEqual(t, request, wrong)
	response := make([]byte, len(request))
	_, err = io.ReadFull(peer, response)
	require.NoError(t, err)
	require.Equal(t, request, response)
}

func TestXTCPProxyYamuxConfig(t *testing.T) {
	cfg := netpkg.NewXTCPYamuxConfig()
	require.Equal(t, uint32(512*1024), cfg.InitialStreamWindowSize)
	require.Equal(t, uint32(6*1024*1024), cfg.MaxStreamWindowSize)
	require.Equal(t, 10*time.Second, cfg.KeepAliveInterval)
	require.Equal(t, io.Discard, cfg.LogOutput)
	require.NoError(t, fmux.VerifyConfig(cfg))
}

func TestReadNatHoleSidUsesSelectedWireProtocol(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wireProtocol string
	}{
		{name: "v2", wireProtocol: wire.ProtocolV2},
		{name: "v1", wireProtocol: wire.ProtocolV1},
		{name: "default", wireProtocol: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			setPipeDeadline(t, client, server)

			errCh := make(chan error, 1)
			go func() {
				writer := msg.NewConn(server, msg.NewReadWriter(server, tc.wireProtocol))
				errCh <- writer.WriteMsg(&msg.NatHoleSid{Sid: "sid"})
			}()

			out, err := readNatHoleSid(client, tc.wireProtocol)
			require.NoError(t, err)
			require.Equal(t, "sid", out.Sid)
			require.NoError(t, <-errCh)
		})
	}
}

func setPipeDeadline(t *testing.T, conns ...net.Conn) {
	t.Helper()

	deadline := time.Now().Add(time.Second)
	for _, conn := range conns {
		require.NoError(t, conn.SetDeadline(deadline))
	}
}

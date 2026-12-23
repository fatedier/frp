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

package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	goliblog "github.com/fatedier/golib/log"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/wire"
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
)

func TestProxyWorkConnEncryptionBlock(t *testing.T) {
	cfg := &v1.TCPProxyConfig{}
	cfg.Transport.UseEncryption = true
	key := []byte("work-key")
	for _, name := range []string{"provided", "key-only"} {
		t.Run(name, func(t *testing.T) {
			opts := &Options{Configurer: cfg, EncryptionKey: bytes.Clone(key)}
			if name == "provided" {
				block, err := libcrypto.NewBlock(key)
				require.NoError(t, err)
				opts.EncryptionBlock = block
				opts.EncryptionKey = []byte("ignored")
			}
			proxy, err := NewProxy(t.Context(), opts)
			require.NoError(t, err)
			pxy := proxy.(*TCPProxy)
			require.NotNil(t, pxy.encryptionBlock)
			if opts.EncryptionBlock != nil {
				require.Same(t, opts.EncryptionBlock, pxy.encryptionBlock)
			}
			clear(opts.EncryptionKey)

			var buf bytes.Buffer
			raw := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&buf, &buf, nil), nil)
			conn, err := pxy.wrapWorkConn(raw)
			require.NoError(t, err)
			defer conn.Close()
			_, err = io.WriteString(conn, "work payload")
			require.NoError(t, err)
			got, err := libcrypto.Decode(buf.Bytes(), key)
			require.NoError(t, err)
			require.Equal(t, "work payload", string(got))
		})
	}
}

func TestWorkConnStartWritesStartWorkConn(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	serverMsgConn := msg.NewConn(server, msg.NewV2ReadWriter(server))
	clientMsgConn := msg.NewConn(client, msg.NewV2ReadWriter(client))
	workConn := NewWorkConn(serverMsgConn)

	in := &msg.StartWorkConn{ProxyName: "tcp", SrcAddr: "127.0.0.1", SrcPort: 1234}
	type startResult struct {
		conn net.Conn
		err  error
	}
	resultCh := make(chan startResult, 1)
	go func() {
		conn, err := workConn.Start(in)
		resultCh <- startResult{conn: conn, err: err}
	}()

	out, err := clientMsgConn.ReadMsg()
	require.NoError(t, err)
	require.Equal(t, in, out)

	result := <-resultCh
	require.NoError(t, result.err)
	require.Same(t, serverMsgConn, result.conn)
}

type countingAddr struct {
	net.Addr
	calls int
}

func (a *countingAddr) String() string {
	a.calls++
	return a.Addr.String()
}

func TestGetWorkConnFromPoolDebugAddress(t *testing.T) {
	for _, level := range []goliblog.Level{log.InfoLevel, log.DebugLevel} {
		t.Run(level.String(), func(t *testing.T) {
			var logs, payload bytes.Buffer
			t.Cleanup(log.SetLogger(level, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
			addr := &countingAddr{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}}
			conn := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&payload, &payload, nil), nil)
			conn.SetRemoteAddr(addr)
			rw := msg.NewV2ReadWriter(conn)
			pxy := &BaseProxy{
				name: "tcp",
				ctx:  xlog.NewContext(t.Context(), xlog.New().AppendPrefix("run")),
				getWorkConnFn: func() (*WorkConn, error) {
					return NewWorkConn(msg.NewConn(conn, rw)), nil
				},
			}
			workConn, err := pxy.GetWorkConnFromPool(nil, nil)
			require.NoError(t, err)
			defer workConn.Close()
			var start msg.StartWorkConn
			require.NoError(t, rw.ReadMsgInto(&start))
			require.Equal(t, msg.StartWorkConn{ProxyName: "tcp"}, start)
			if level == log.DebugLevel {
				require.Equal(t, 1, addr.calls)
				require.Contains(t, logs.String(), "[D] [run] get a new work connection: [127.0.0.1:1234]\n")
			} else {
				require.Zero(t, addr.calls)
				require.Zero(t, logs.Len())
			}
		})
	}
}

func TestGetWorkConnFromPoolStartWorkConnUnchangedForUDPWireV2(t *testing.T) {
	startMsg := getStartWorkConnFromPool(t, &v1.UDPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{Name: "udp", Type: string(v1.ProxyTypeUDP)},
	}, wire.ProtocolV2)

	require.Equal(t, msg.StartWorkConn{ProxyName: "udp"}, startMsg)
}

func TestGetWorkConnFromPoolLeavesRawTCPPayloadUnframed(t *testing.T) {
	startMsg := getStartWorkConnFromPool(t, &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{Name: "tcp", Type: string(v1.ProxyTypeTCP)},
	}, wire.ProtocolV2)

	require.Equal(t, msg.StartWorkConn{ProxyName: "tcp"}, startMsg)
}

func getStartWorkConnFromPool(t *testing.T, cfg v1.ProxyConfigurer, wireProtocol string) msg.StartWorkConn {
	t.Helper()

	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	serverMsgConn := msg.NewConn(server, msg.NewV2ReadWriter(server))
	clientMsgConn := msg.NewConn(client, msg.NewV2ReadWriter(client))
	pxy := &BaseProxy{
		name:         cfg.GetBaseConfig().Name,
		configurer:   cfg,
		poolCount:    0,
		ctx:          context.Background(),
		wireProtocol: wireProtocol,
		getWorkConnFn: func() (*WorkConn, error) {
			return NewWorkConn(serverMsgConn), nil
		},
	}

	errCh := make(chan error, 1)
	go func() {
		conn, err := pxy.GetWorkConnFromPool(nil, nil)
		if conn != nil {
			conn.Close()
		}
		errCh <- err
	}()

	var startMsg msg.StartWorkConn
	require.NoError(t, clientMsgConn.ReadMsgInto(&startMsg))
	require.NoError(t, <-errCh)
	return startMsg
}

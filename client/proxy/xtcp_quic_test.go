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
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/xlog"
)

const quicTestNextProto = "frp"

func TestListenByQUICAcceptsOnlyExpectedRemoteAddr(t *testing.T) {
	t.Run("accepts connection from expected address", func(t *testing.T) {
		echoAddr := startTCPEchoServer(t)
		pxy, cancel := newQUICTestProxy(t, echoAddr.Port)
		defer cancel()

		listenConn := listenUDP4(t)
		visitorConn := listenUDP4(t)
		raddr := visitorConn.LocalAddr().(*net.UDPAddr)

		errCh := make(chan error, 1)
		go func() {
			errCh <- pxy.listenByQUIC(listenConn, raddr, &msg.StartWorkConn{})
		}()

		clientConn := dialQUICTest(pxy.ctx, t, visitorConn, listenConn.LocalAddr())

		streamCtx, streamCancel := context.WithTimeout(pxy.ctx, 5*time.Second)
		defer streamCancel()
		stream, err := clientConn.OpenStreamSync(streamCtx)
		require.NoError(t, err)
		payload := []byte("ping")
		_, err = stream.Write(payload)
		require.NoError(t, err)

		buf := make([]byte, len(payload))
		_, err = io.ReadFull(stream, buf)
		require.NoError(t, err)
		require.Equal(t, payload, buf)
		require.NoError(t, stream.Close())

		cancel()
		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("listenByQUIC did not return after context cancellation")
		}
	})

	t.Run("rejects connection from unexpected address", func(t *testing.T) {
		pxy, cancel := newQUICTestProxy(t, 0)
		defer cancel()

		listenConn := listenUDP4(t)
		expectedConn := listenUDP4(t)
		visitorConn := listenUDP4(t)
		raddr := expectedConn.LocalAddr().(*net.UDPAddr)
		require.NotEqual(t, raddr.Port, visitorConn.LocalAddr().(*net.UDPAddr).Port)

		errCh := make(chan error, 1)
		go func() {
			errCh <- pxy.listenByQUIC(listenConn, raddr, &msg.StartWorkConn{})
		}()

		clientConn := dialQUICTest(pxy.ctx, t, visitorConn, listenConn.LocalAddr())

		select {
		case err := <-errCh:
			require.Error(t, err)
			require.Contains(t, err.Error(), "unexpected")
		case <-time.After(5 * time.Second):
			t.Fatal("listenByQUIC did not return an error for an unexpected remote address")
		}

		select {
		case <-clientConn.Context().Done():
		case <-time.After(5 * time.Second):
			t.Fatal("client did not observe the connection close")
		}
	})
}

func TestXTCPQUICAcceptTimeout(t *testing.T) {
	tests := []struct {
		name      string
		clientCfg *v1.ClientCommonConfig
		expected  time.Duration
	}{
		{
			name:      "nil client config falls back to minimum",
			clientCfg: nil,
			expected:  30 * time.Second,
		},
		{
			name:      "zero dial timeout falls back to minimum",
			clientCfg: &v1.ClientCommonConfig{},
			expected:  30 * time.Second,
		},
		{
			name: "negative dial timeout falls back to minimum",
			clientCfg: &v1.ClientCommonConfig{
				Transport: v1.ClientTransportConfig{DialServerTimeout: -5},
			},
			expected: 30 * time.Second,
		},
		{
			name: "shorter dial timeout uses minimum",
			clientCfg: &v1.ClientCommonConfig{
				Transport: v1.ClientTransportConfig{DialServerTimeout: 10},
			},
			expected: 30 * time.Second,
		},
		{
			name: "longer dial timeout overrides minimum",
			clientCfg: &v1.ClientCommonConfig{
				Transport: v1.ClientTransportConfig{DialServerTimeout: 45},
			},
			expected: 45 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pxy := &XTCPProxy{BaseProxy: &BaseProxy{clientCfg: tc.clientCfg}}
			require.Equal(t, tc.expected, pxy.quicAcceptTimeout())
		})
	}
}

func TestListenByQUICAcceptTimeoutAndEstablishedSession(t *testing.T) {
	t.Run("returns deadline exceeded and closes socket when peer never dials", func(t *testing.T) {
		origTimeout := xtcpQUICAcceptMinTimeout
		xtcpQUICAcceptMinTimeout = 50 * time.Millisecond
		t.Cleanup(func() { xtcpQUICAcceptMinTimeout = origTimeout })

		pxy, cancel := newQUICTestProxy(t, 0)
		defer cancel()

		listenConn := listenUDP4(t)
		expectedPeer := listenUDP4(t)
		raddr := expectedPeer.LocalAddr().(*net.UDPAddr)

		errCh := make(chan error, 1)
		go func() {
			errCh <- pxy.listenByQUIC(listenConn, raddr, &msg.StartWorkConn{})
		}()

		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("listenByQUIC did not return after accept timeout")
		}

		_, err := listenConn.WriteToUDP([]byte("probe"), raddr)
		require.ErrorIs(t, err, net.ErrClosed)
	})

	t.Run("established connection survives past initial accept timeout", func(t *testing.T) {
		origTimeout := xtcpQUICAcceptMinTimeout
		xtcpQUICAcceptMinTimeout = 250 * time.Millisecond
		t.Cleanup(func() { xtcpQUICAcceptMinTimeout = origTimeout })

		echoAddr := startTCPEchoServer(t)
		pxy, cancel := newQUICTestProxy(t, echoAddr.Port)
		defer cancel()

		listenConn := listenUDP4(t)
		visitorConn := listenUDP4(t)
		raddr := visitorConn.LocalAddr().(*net.UDPAddr)

		errCh := make(chan error, 1)
		go func() {
			errCh <- pxy.listenByQUIC(listenConn, raddr, &msg.StartWorkConn{})
		}()

		clientConn := dialQUICTest(pxy.ctx, t, visitorConn, listenConn.LocalAddr())

		// Wait past the initial accept timeout; the accepted session must stay alive.
		select {
		case err := <-errCh:
			t.Fatalf("listenByQUIC exited prematurely after accept timeout: %v", err)
		case <-time.After(400 * time.Millisecond):
		}

		streamCtx, streamCancel := context.WithTimeout(pxy.ctx, 5*time.Second)
		defer streamCancel()
		stream, err := clientConn.OpenStreamSync(streamCtx)
		require.NoError(t, err)
		payload := []byte("after-accept-timeout")
		_, err = stream.Write(payload)
		require.NoError(t, err)

		buf := make([]byte, len(payload))
		_, err = io.ReadFull(stream, buf)
		require.NoError(t, err)
		require.Equal(t, payload, buf)
		require.NoError(t, stream.Close())

		cancel()
		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("listenByQUIC did not return after context cancellation")
		}

		_, err = listenConn.WriteToUDP([]byte("probe"), raddr)
		require.ErrorIs(t, err, net.ErrClosed)
	})
}

func newQUICTestProxy(t *testing.T, localPort int) (*XTCPProxy, context.CancelFunc) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	cfg := &v1.XTCPProxyConfig{ProxyBaseConfig: v1.ProxyBaseConfig{
		Name:         "xtcp-quic-test",
		Type:         "xtcp",
		ProxyBackend: v1.ProxyBackend{LocalIP: "127.0.0.1", LocalPort: localPort},
	}}
	clientCfg := &v1.ClientCommonConfig{}
	clientCfg.Transport.QUIC.Complete()
	return &XTCPProxy{
		BaseProxy: &BaseProxy{
			baseCfg:   &cfg.ProxyBaseConfig,
			clientCfg: clientCfg,
			xl:        xlog.New(),
			ctx:       ctx,
		},
		cfg: cfg,
	}, cancel
}

func listenUDP4(t *testing.T) *net.UDPConn {
	t.Helper()

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func dialQUICTest(ctx context.Context, t *testing.T, conn *net.UDPConn, addr net.Addr) *quic.Conn {
	t.Helper()

	tlsConfig, err := transport.NewClientTLSConfig("", "", "", addr.String())
	require.NoError(t, err)
	tlsConfig.NextProtos = []string{quicTestNextProto}
	quicConn, err := quic.Dial(ctx, conn, addr, tlsConfig, &quic.Config{
		MaxIdleTimeout:     30 * time.Second,
		MaxIncomingStreams: 100000,
		KeepAlivePeriod:    10 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = quicConn.CloseWithError(0, "") })
	return quicConn
}

func startTCPEchoServer(t *testing.T) *net.TCPAddr {
	t.Helper()

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr)
}

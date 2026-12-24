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

package visitor

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	fmux "github.com/fatedier/yamux"
	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/transport"
)

func TestXTCPVisitorYamuxConfig(t *testing.T) {
	cfg := newXTCPYamuxConfig()
	require.Equal(t, uint32(512*1024), cfg.InitialStreamWindowSize)
	require.Equal(t, uint32(6*1024*1024), cfg.MaxStreamWindowSize)
	require.Equal(t, 10*time.Second, cfg.KeepAliveInterval)
	require.Equal(t, io.Discard, cfg.LogOutput)
	require.NoError(t, fmux.VerifyConfig(cfg))
}

func listenXTCPUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

type xtcpTestVisitor struct {
	*XTCPVisitor
	state *tunnelState
	peer  *net.UDPAddr
}

func newXTCPTestVisitor(t *testing.T, protocol string) *xtcpTestVisitor {
	t.Helper()
	socket := listenXTCPUDP(t)
	ctx, cancel := context.WithCancel(t.Context())
	sv := &XTCPVisitor{
		BaseVisitor:   &BaseVisitor{ctx: ctx},
		cancel:        cancel,
		startTunnelCh: make(chan struct{}, 1),
	}
	var state *tunnelState
	if protocol == "quic" {
		tlsConfig, err := transport.NewServerTLSConfig("", "", "")
		require.NoError(t, err)
		tlsConfig.NextProtos = []string{"frp"}
		listener, err := quic.Listen(socket, tlsConfig, &quic.Config{MaxIncomingStreams: 1})
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		qs := &QUICTunnelSession{}
		sv.session, state = qs, &qs.tunnelState
	} else {
		ks := &KCPTunnelSession{}
		sv.session, state = ks, &ks.tunnelState
	}
	t.Cleanup(sv.Close)
	return &xtcpTestVisitor{sv, state, socket.LocalAddr().(*net.UDPAddr)}
}

func (sv *xtcpTestVisitor) initTunnel(t *testing.T) tunnelHandle {
	t.Helper()
	require.NoError(t, sv.session.Init(sv.ctx, listenXTCPUDP(t), sv.peer))
	require.NotNil(t, sv.state.current)
	require.False(t, sv.state.current.isClosed())
	return sv.state.current
}

func requireXTCPClosed(t *testing.T, h tunnelHandle) {
	t.Helper()
	require.True(t, h.isClosed())
	var socket *net.UDPConn
	switch h := h.(type) {
	case *kcpTunnelHandle:
		socket = h.lConn
	case *quicTunnelHandle:
		socket = h.listenConn
	}
	require.ErrorIs(t, socket.SetDeadline(time.Time{}), net.ErrClosed)
}

func waitXTCPResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel operation did not return")
		return nil
	}
}

// OpenStreamSync first selects on Done when it has queued a stream for credit.
type streamWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (ctx streamWaitContext) Done() <-chan struct{} {
	select {
	case ctx.waiting <- struct{}{}:
	default:
	}
	return ctx.Context.Done()
}

func TestXTCPQUICBlockedOpen(t *testing.T) {
	for _, mode := range []string{"close", "replace"} {
		t.Run(mode, func(t *testing.T) {
			sv := newXTCPTestVisitor(t, "quic")
			old := sv.initTunnel(t)
			first, err := sv.getTunnelConn(sv.ctx)
			require.NoError(t, err)
			defer first.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			waiting := make(chan struct{}, 1)
			opened := make(chan error, 1)
			go func() {
				_, err := sv.getTunnelConn(streamWaitContext{ctx, waiting})
				opened <- err
			}()
			select {
			case <-waiting:
			case err := <-opened:
				t.Fatalf("second open returned before blocking: %v", err)
			case <-ctx.Done():
				t.Fatal("second open never waited for stream credit")
			}

			done := make(chan error, 1)
			if mode == "close" {
				go func() {
					sv.session.Close()
					done <- nil
				}()
			} else {
				socket := listenXTCPUDP(t)
				go func() { done <- sv.session.Init(sv.ctx, socket, sv.peer) }()
			}
			require.NoError(t, waitXTCPResult(t, done))
			require.ErrorIs(t, waitXTCPResult(t, opened), net.ErrClosed)
			requireXTCPClosed(t, old)
			if mode == "replace" {
				conn, err := sv.getTunnelConn(sv.ctx)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}
			require.Empty(t, sv.startTunnelCh)
		})
	}
}

func TestXTCPQUICStreamTimeout(t *testing.T) {
	sv := newXTCPTestVisitor(t, "quic")
	current := sv.initTunnel(t)
	first, err := sv.getTunnelConn(sv.ctx)
	require.NoError(t, err)
	defer first.Close()

	ctx, cancel := context.WithTimeout(sv.ctx, 50*time.Millisecond)
	defer cancel()
	_, err = sv.getTunnelConn(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Same(t, current, sv.state.current)
	require.False(t, current.isClosed())
	require.Empty(t, sv.startTunnelCh)
}

func TestXTCPKCPCloseDuringOpen(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	session, err := fmux.Client(client, newXTCPYamuxConfig())
	require.NoError(t, err)
	ks := &KCPTunnelSession{}
	require.NoError(t, ks.publish(t.Context(), &kcpTunnelHandle{session, listenXTCPUDP(t)}))
	t.Cleanup(ks.Close)
	opened := make(chan error, 1)
	go func() {
		_, err := ks.OpenConn(t.Context())
		opened <- err
	}()
	// Read only the first byte so yamux is blocked writing the rest of the SYN.
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err = peer.Read(make([]byte, 1))
	require.NoError(t, err)
	closed := make(chan error, 1)
	go func() {
		ks.Close()
		closed <- nil
	}()
	require.NoError(t, waitXTCPResult(t, closed))
	require.Error(t, waitXTCPResult(t, opened))
	require.True(t, session.IsClosed())
}

func TestXTCPQUICDialContext(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			peer, socket := listenXTCPUDP(t), listenXTCPUDP(t)
			cfg := &v1.ClientCommonConfig{}
			cfg.Transport.DialServerTimeout = 1
			qs := NewQUICTunnelSession(cfg)
			t.Cleanup(qs.Close)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- qs.Init(ctx, socket, peer.LocalAddr().(*net.UDPAddr)) }()

			// The first datagram proves the handshake is in flight.
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
			_, _, err := peer.ReadFromUDP(make([]byte, 2048))
			require.NoError(t, err)
			if mode == "cancel" {
				cancel()
				require.ErrorIs(t, waitXTCPResult(t, result), context.Canceled)
			} else {
				require.ErrorIs(t, waitXTCPResult(t, result), context.DeadlineExceeded)
				require.NoError(t, ctx.Err())
			}
			require.ErrorIs(t, socket.SetDeadline(time.Time{}), net.ErrClosed)
		})
	}
}

func TestXTCPTunnelLifecycle(t *testing.T) {
	for _, protocol := range []string{"kcp", "quic"} {
		t.Run(protocol, func(t *testing.T) {
			sv := newXTCPTestVisitor(t, protocol)
			old := sv.initTunnel(t)
			current := sv.initTunnel(t)
			requireXTCPClosed(t, old)

			ctx, cancel := context.WithCancel(sv.ctx)
			cancel()
			_, err := sv.getTunnelConn(ctx)
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, sv.startTunnelCh)
			require.Same(t, current, sv.state.current)
			conn, err := sv.getTunnelConn(sv.ctx)
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			for _, caller := range []context.Context{sv.ctx, ctx} {
				// Fail the transport, leaving the UDP socket for the reset to close.
				switch h := current.(type) {
				case *kcpTunnelHandle:
					require.NoError(t, h.session.Close())
				case *quicTunnelHandle:
					require.NoError(t, h.session.CloseWithError(1, "failed"))
				}
				_, err = sv.getTunnelConn(caller)
				require.Error(t, err)
				requireXTCPClosed(t, current)
				require.Nil(t, sv.state.current)
				require.Len(t, sv.startTunnelCh, 1)
				<-sv.startTunnelCh
				current = sv.initTunnel(t)
			}
			sv.Close()
			requireXTCPClosed(t, current)
			socket := listenXTCPUDP(t)
			require.ErrorIs(t, sv.session.Init(t.Context(), socket, sv.peer), net.ErrClosed)
			require.ErrorIs(t, socket.SetDeadline(time.Time{}), net.ErrClosed)
			require.Nil(t, sv.state.current)
		})
	}
}

func TestXTCPRejectLateTunnel(t *testing.T) {
	for _, protocol := range []string{"kcp", "quic"} {
		t.Run(protocol, func(t *testing.T) {
			sv := newXTCPTestVisitor(t, protocol)
			current := sv.initTunnel(t)
			ctx, cancel := context.WithCancel(sv.ctx)
			cancel()
			socket := listenXTCPUDP(t)
			require.ErrorIs(t, sv.session.Init(ctx, socket, sv.peer), context.Canceled)
			require.ErrorIs(t, socket.SetDeadline(time.Time{}), net.ErrClosed)
			require.Same(t, current, sv.state.current)

			// Reproduce cancellation and Close just before publication, after dial succeeded.
			pending := newXTCPTestVisitor(t, protocol)
			candidate := pending.initTunnel(t)
			pending.state.current = nil
			require.ErrorIs(t, sv.state.publish(ctx, candidate), context.Canceled)
			requireXTCPClosed(t, candidate)
			require.Same(t, current, sv.state.current)
			require.False(t, current.isClosed())

			candidate = pending.initTunnel(t)
			pending.state.current = nil
			sv.Close()
			require.ErrorIs(t, sv.state.publish(t.Context(), candidate), net.ErrClosed)
			requireXTCPClosed(t, candidate)
			require.Nil(t, sv.state.current)
		})
	}
}

type rebuildOnMiss struct {
	TunnelSession
	rebuild func()
}

func (s rebuildOnMiss) OpenConn(ctx context.Context) (net.Conn, error) {
	conn, err := s.TunnelSession.OpenConn(ctx)
	s.rebuild()
	return conn, err
}

func TestXTCPNoTunnelSession(t *testing.T) {
	sv := newXTCPTestVisitor(t, "kcp")
	ctx, cancel := context.WithCancel(sv.ctx)
	cancel()
	_, err := sv.getTunnelConn(ctx)
	require.ErrorIs(t, err, ErrNoTunnelSession)
	require.Empty(t, sv.startTunnelCh)

	// Publish between the missing-session observation and getTunnelConn's error handling.
	session := sv.session
	sv.session = rebuildOnMiss{session, func() { sv.initTunnel(t) }}
	_, err = sv.getTunnelConn(sv.ctx)
	sv.session = session
	require.ErrorIs(t, err, ErrNoTunnelSession)
	require.Len(t, sv.startTunnelCh, 1)
	<-sv.startTunnelCh
	require.NotNil(t, sv.state.current)
	require.False(t, sv.state.current.isClosed())

	sv.Close()
	_, err = sv.getTunnelConn(t.Context())
	require.ErrorIs(t, err, ErrNoTunnelSession)
	require.Empty(t, sv.startTunnelCh)
}

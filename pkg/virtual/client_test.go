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

package virtual

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/util/version"
)

type virtualPeerConn struct {
	conn       net.Conn
	login      *msg.Login
	proxyReady chan string
	closed     chan struct{}
}

func newTestVirtualClient(t *testing.T, proxyName string) *Client {
	t.Helper()
	cfg := &v1.ClientCommonConfig{}
	vc, err := NewClient(ClientOptions{
		Common: cfg,
		Spec: &msg.ClientSpec{
			Type:           "ssh-tunnel",
			AlwaysAuthPass: true,
		},
	})
	require.NoError(t, err)
	if proxyName != "" {
		pc := &v1.TCPProxyConfig{}
		pc.Name = proxyName
		pc.Type = string(v1.ProxyTypeTCP)
		pc.Complete()
		vc.UpdateProxyConfigurer([]v1.ProxyConfigurer{pc})
	}
	return vc
}

func startMockVirtualPeer(t *testing.T, ln net.Listener, runID string) (<-chan *virtualPeerConn, <-chan struct{}) {
	t.Helper()
	accepted := make(chan *virtualPeerConn, 4)
	done := make(chan struct{})

	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			rw := msg.NewV1ReadWriter(conn)
			raw, err := rw.ReadMsg()
			if err != nil {
				_ = conn.Close()
				continue
			}
			loginMsg, ok := raw.(*msg.Login)
			if !ok {
				_ = conn.Close()
				continue
			}
			if err := rw.WriteMsg(&msg.LoginResp{
				Version: version.Full(),
				RunID:   runID,
			}); err != nil {
				_ = conn.Close()
				continue
			}
			peer := &virtualPeerConn{
				conn:       conn,
				login:      loginMsg,
				proxyReady: make(chan string, 4),
				closed:     make(chan struct{}),
			}
			go func() {
				defer close(peer.closed)
				defer conn.Close()
				for {
					m, err := rw.ReadMsg()
					if err != nil {
						return
					}
					if newProxy, ok := m.(*msg.NewProxy); ok {
						if err := rw.WriteMsg(&msg.NewProxyResp{
							ProxyName:  newProxy.ProxyName,
							RemoteAddr: "127.0.0.1:6000",
						}); err != nil {
							return
						}
						peer.proxyReady <- newProxy.ProxyName
					}
				}
			}()
			accepted <- peer
		}
	}()
	return accepted, done
}

func TestClientReconnectsAfterControlDisconnect(t *testing.T) {
	vc := newTestVirtualClient(t, "virtual-reconnect")
	accepted, peerLoopDone := startMockVirtualPeer(t, vc.PeerListener(), "virtual-run-1")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- vc.Run(ctx)
	}()

	var first *virtualPeerConn
	select {
	case first = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial virtual client login")
	}
	select {
	case name := <-first.proxyReady:
		require.Equal(t, "virtual-reconnect", name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial proxy registration")
	}

	// Simulate an unexpected control connection drop; PeerListener must stay open for reconnect.
	require.NoError(t, first.conn.Close())
	select {
	case <-first.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first peer reader to exit")
	}

	var second *virtualPeerConn
	select {
	case second = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for virtual client to reconnect after control disconnect")
	}
	require.Equal(t, "virtual-run-1", second.login.RunID)
	select {
	case name := <-second.proxyReady:
		require.Equal(t, "virtual-reconnect", name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proxy re-registration after reconnect")
	}

	vc.Close()
	select {
	case err := <-runErrCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for virtual client Run to exit after Close")
	}
	select {
	case <-second.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second peer connection to close")
	}
	select {
	case <-peerLoopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PeerListener accept loop to exit")
	}
}

func TestClientRunCancelClosesPeerListener(t *testing.T) {
	vc := newTestVirtualClient(t, "virtual-cancel")
	accepted, peerLoopDone := startMockVirtualPeer(t, vc.PeerListener(), "virtual-run-cancel")

	ctx, cancel := context.WithCancel(t.Context())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- vc.Run(ctx)
	}()

	var peer *virtualPeerConn
	select {
	case peer = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial virtual client login")
	}
	select {
	case name := <-peer.proxyReady:
		require.Equal(t, "virtual-cancel", name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial proxy registration")
	}

	// Canceling ctx without explicitly calling Close must stop the service and close PeerListener.
	cancel()
	select {
	case err := <-runErrCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for virtual client Run to exit after cancel")
	}
	select {
	case <-peer.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer connection to observe EOF after cancel")
	}
	select {
	case <-peerLoopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PeerListener accept loop to exit after cancel")
	}

	_, err := vc.PeerListener().Accept()
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestClientCloseBeforeRun(t *testing.T) {
	vc := newTestVirtualClient(t, "")
	vc.Close()

	_, err := vc.PeerListener().Accept()
	require.ErrorIs(t, err, net.ErrClosed)

	err = vc.Run(t.Context())
	require.ErrorIs(t, err, context.Canceled)
}

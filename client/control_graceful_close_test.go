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

package client

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/client/proxy"
	"github.com/fatedier/frp/pkg/auth"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
)

type blockingWriteConn struct {
	net.Conn

	blockWrites  atomic.Bool
	writeEntered chan struct{}
	enteredOnce  sync.Once
	closedCh     chan struct{}
	closeOnce    sync.Once
}

func newBlockingWriteConn(c net.Conn) *blockingWriteConn {
	return &blockingWriteConn{
		Conn:         c,
		writeEntered: make(chan struct{}),
		closedCh:     make(chan struct{}),
	}
}

func (c *blockingWriteConn) Write(p []byte) (int, error) {
	if c.blockWrites.Load() {
		c.enteredOnce.Do(func() { close(c.writeEntered) })
		<-c.closedCh
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *blockingWriteConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return c.Conn.Close()
}

type trackingMsgConnector struct {
	closeCalls atomic.Int32
	onClose    func()
}

func (*trackingMsgConnector) Connect() (*msg.Conn, error) { return nil, net.ErrClosed }

func (c *trackingMsgConnector) Close() error {
	c.closeCalls.Add(1)
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

func newTestControlForGracefulClose(t *testing.T, clientConn net.Conn) (*Control, *trackingMsgConnector) {
	t.Helper()
	common := &v1.ClientCommonConfig{
		Transport: v1.ClientTransportConfig{
			HeartbeatInterval: -1,
			HeartbeatTimeout:  -1,
		},
	}
	require.NoError(t, common.Complete())

	clientAuth, err := auth.BuildClientAuth(&common.Auth)
	require.NoError(t, err)

	connector := &trackingMsgConnector{}
	sessionCtx := &SessionContext{
		Common:    common,
		RunID:     "graceful-close-test",
		Conn:      msg.NewConn(clientConn, msg.NewV1ReadWriter(clientConn)),
		Auth:      clientAuth,
		Connector: connector,
	}
	ctl, err := NewControl(context.Background(), sessionCtx)
	require.NoError(t, err)
	return ctl, connector
}

func newTestTCPProxyConfigs(names ...string) []v1.ProxyConfigurer {
	cfgs := make([]v1.ProxyConfigurer, 0, len(names))
	for _, name := range names {
		pc := &v1.TCPProxyConfig{}
		pc.Name = name
		pc.Type = string(v1.ProxyTypeTCP)
		pc.Complete()
		cfgs = append(cfgs, pc)
	}
	return cfgs
}

func TestControlGracefulCloseSendsCloseProxyWithinGracePeriod(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	ctl, connector := newTestControlForGracefulClose(t, clientConn)

	closedProxies := make(chan string, 4)
	peerEOF := make(chan struct{})
	go func() {
		defer close(peerEOF)
		rw := msg.NewV1ReadWriter(serverConn)
		for {
			m, err := rw.ReadMsg()
			if err != nil {
				return
			}
			switch v := m.(type) {
			case *msg.NewProxy:
				_ = rw.WriteMsg(&msg.NewProxyResp{
					ProxyName:  v.ProxyName,
					RemoteAddr: "127.0.0.1:6000",
				})
			case *msg.CloseProxy:
				closedProxies <- v.ProxyName
			}
		}
	}()

	ctl.Run(newTestTCPProxyConfigs("p1", "p2"), nil)
	t.Cleanup(func() {
		_ = ctl.Close()
		waitLifecycleSignal(t, ctl.Done())
	})

	require.Eventually(t, func() bool {
		ps1, ok1 := ctl.pm.GetProxyStatus("p1")
		ps2, ok2 := ctl.pm.GetProxyStatus("p2")
		return ok1 && ok2 && ps1.Phase == proxy.ProxyPhaseRunning && ps2.Phase == proxy.ProxyPhaseRunning
	}, 3*time.Second, time.Millisecond)

	const grace = 120 * time.Millisecond
	start := time.Now()
	require.NoError(t, ctl.GracefulClose(grace))
	elapsed := time.Since(start)

	waitLifecycleSignal(t, peerEOF)
	waitLifecycleSignal(t, ctl.Done())

	var got []string
	for range 2 {
		select {
		case name := <-closedProxies:
			got = append(got, name)
		default:
		}
	}
	require.ElementsMatch(t, []string{"p1", "p2"}, got, "GracefulClose(d > 0) must flush CloseProxy messages before closing session")
	require.GreaterOrEqual(t, elapsed, grace/2, "GracefulClose(d > 0) should wait during grace period when peer stays open")
	require.Equal(t, int32(1), connector.closeCalls.Load())
}

func TestControlGracefulCloseNonPositiveDoesNotBlockOnFullQueue(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		t.Run(d.String(), func(t *testing.T) {
			rawClient, serverConn := net.Pipe()
			clientConn := newBlockingWriteConn(rawClient)
			t.Cleanup(func() {
				_ = clientConn.Close()
				_ = serverConn.Close()
			})

			ctl, connector := newTestControlForGracefulClose(t, clientConn)

			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				rw := msg.NewV1ReadWriter(serverConn)
				for {
					m, err := rw.ReadMsg()
					if err != nil {
						return
					}
					if v, ok := m.(*msg.NewProxy); ok {
						_ = rw.WriteMsg(&msg.NewProxyResp{
							ProxyName:  v.ProxyName,
							RemoteAddr: "127.0.0.1:6000",
						})
					}
				}
			}()

			ctl.Run(newTestTCPProxyConfigs("p1"), nil)
			require.Eventually(t, func() bool {
				ps, ok := ctl.pm.GetProxyStatus("p1")
				return ok && ps.Phase == proxy.ProxyPhaseRunning
			}, 3*time.Second, time.Millisecond)

			// Stall writes and fill the dispatcher send queue completely.
			clientConn.blockWrites.Store(true)
			require.NoError(t, ctl.msgDispatcher.Send(&msg.Ping{}))
			waitLifecycleSignal(t, clientConn.writeEntered)
			for range 100 {
				require.NoError(t, ctl.msgDispatcher.Send(&msg.Ping{}))
			}

			done := make(chan error, 1)
			start := time.Now()
			go func() {
				done <- ctl.GracefulClose(d)
			}()

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatalf("GracefulClose(%v) blocked on full dispatcher send queue", d)
			}
			require.Less(t, time.Since(start), 500*time.Millisecond)
			waitLifecycleSignal(t, ctl.Done())
			waitLifecycleSignal(t, peerDone)
			require.Equal(t, int32(1), connector.closeCalls.Load())
		})
	}
}

func TestControlGracefulCloseBoundedWithBlockedWriteAndSyncReadHandler(t *testing.T) {
	rawClient, serverConn := net.Pipe()
	clientConn := newBlockingWriteConn(rawClient)
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	ctl, connector := newTestControlForGracefulClose(t, clientConn)

	// Install a synchronous readLoop handler that stays occupied until timeout closes
	// the control connection, reproducing the combined blocked-write + full-queue +
	// occupied-readLoop deadlock.
	inSyncHandler := make(chan struct{})
	ctl.msgDispatcher.RegisterHandler(&msg.Pong{}, func(msg.Message) {
		close(inSyncHandler)
		<-clientConn.closedCh
		_ = ctl.pm.GetAllProxyStatus()
	})

	peerRW := msg.NewV1ReadWriter(serverConn)
	proxyStarted := make(chan struct{}, 1)
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		for {
			m, err := peerRW.ReadMsg()
			if err != nil {
				return
			}
			if v, ok := m.(*msg.NewProxy); ok {
				_ = peerRW.WriteMsg(&msg.NewProxyResp{
					ProxyName:  v.ProxyName,
					RemoteAddr: "127.0.0.1:6000",
				})
				select {
				case proxyStarted <- struct{}{}:
				default:
				}
			}
		}
	}()

	ctl.Run(newTestTCPProxyConfigs("p1"), nil)
	waitLifecycleSignal(t, proxyStarted)
	require.Eventually(t, func() bool {
		ps, ok := ctl.pm.GetProxyStatus("p1")
		return ok && ps.Phase == proxy.ProxyPhaseRunning
	}, 3*time.Second, time.Millisecond)

	// Occupy readLoop with the synchronous handler.
	require.NoError(t, peerRW.WriteMsg(&msg.Pong{}))
	waitLifecycleSignal(t, inSyncHandler)

	// Stall writes and fill the dispatcher send queue so pm.Close blocks in Send(CloseProxy).
	clientConn.blockWrites.Store(true)
	require.NoError(t, ctl.msgDispatcher.Send(&msg.Ping{}))
	waitLifecycleSignal(t, clientConn.writeEntered)
	for range 100 {
		require.NoError(t, ctl.msgDispatcher.Send(&msg.Ping{}))
	}

	const grace = 80 * time.Millisecond
	closeDone := make(chan error, 1)
	start := time.Now()
	go func() {
		closeDone <- ctl.GracefulClose(grace)
	}()

	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("GracefulClose(d > 0) deadlocked under blocked write, full queue, and occupied readLoop")
	}
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, grace/2, "timeout should respect caller budget d before forcing close")
	require.Less(t, elapsed, time.Second, "GracefulClose should complete promptly once budget d expires")

	waitLifecycleSignal(t, ctl.Done())
	waitLifecycleSignal(t, peerDone)
	require.Equal(t, int32(1), connector.closeCalls.Load())
}

func TestControlGracefulCloseReturnsEarlyWhenPeerAlreadyClosed(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	ctl, _ := newTestControlForGracefulClose(t, clientConn)
	ctl.Run(nil, nil)

	// Close the peer so the control dispatcher and worker exit before GracefulClose is called.
	require.NoError(t, serverConn.Close())
	waitLifecycleSignal(t, ctl.Done())

	start := time.Now()
	require.NoError(t, ctl.GracefulClose(2*time.Second))
	require.Less(t, time.Since(start), 500*time.Millisecond, "GracefulClose should not wait full grace period when control already exited")
}

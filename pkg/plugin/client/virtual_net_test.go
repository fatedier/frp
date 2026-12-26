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

package client

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/vnet"
)

type vnetHookConn struct {
	net.Conn
	readCalled atomic.Bool
	closeCount atomic.Int32
	onClose    func()
}

func (c *vnetHookConn) Read(p []byte) (int, error) {
	c.readCalled.Store(true)
	if c.Conn != nil {
		return c.Conn.Read(p)
	}
	return 0, io.EOF
}

func (c *vnetHookConn) Close() error {
	c.closeCount.Add(1)
	if c.onClose != nil {
		c.onClose()
	}
	if c.Conn != nil {
		return c.Conn.Close()
	}
	return nil
}

func TestVirtualNetPluginClosePreventsReentry(t *testing.T) {
	ctrl := vnet.NewController(v1.VirtualNetConfig{})
	t.Cleanup(func() { _ = ctrl.Stop() })

	plg, err := NewVirtualNetPlugin(PluginContext{
		Name:           "vnet-test",
		VnetController: ctrl,
	}, &v1.VirtualNetPluginOptions{})
	require.NoError(t, err)
	p := plg.(*VirtualNetPlugin)

	require.NoError(t, p.Close())

	lateConn := &vnetHookConn{}
	p.Handle(t.Context(), &ConnectionInfo{Conn: lateConn})

	require.Equal(t, int32(1), lateConn.closeCount.Load())
	require.False(t, lateConn.readCalled.Load(), "closed plugin must not start controller read loop")

	p.mu.Lock()
	require.True(t, p.closed)
	require.Nil(t, p.conns)
	p.mu.Unlock()
}

func TestVirtualNetPluginCloseOutsideLockSupportsSyncRemoveConn(t *testing.T) {
	p := &VirtualNetPlugin{
		conns: make(map[io.ReadWriteCloser]struct{}),
	}

	var conn *vnetHookConn
	conn = &vnetHookConn{
		onClose: func() {
			// Must not deadlock when Close invokes conn.Close synchronously.
			p.RemoveConn(conn)
		},
	}
	p.conns[conn] = struct{}{}

	require.NoError(t, p.Close())
	require.NoError(t, p.Close()) // idempotent
	require.Equal(t, int32(1), conn.closeCount.Load())

	p.mu.Lock()
	require.True(t, p.closed)
	require.Nil(t, p.conns)
	p.mu.Unlock()
}

func TestVirtualNetPluginConcurrentHandleCloseRemoveNoRace(t *testing.T) {
	const (
		iterations = 15
		workers    = 8
	)

	for range iterations {
		ctrl := vnet.NewController(v1.VirtualNetConfig{})
		plg, err := NewVirtualNetPlugin(PluginContext{
			Name:           "vnet-race",
			VnetController: ctrl,
		}, &v1.VirtualNetPluginOptions{})
		require.NoError(t, err)
		p := plg.(*VirtualNetPlugin)

		peers := make([]net.Conn, workers)
		servers := make([]*vnetHookConn, workers)
		for i := range workers {
			s, c := net.Pipe()
			peers[i] = c
			var hook *vnetHookConn
			hook = &vnetHookConn{
				Conn: s,
				onClose: func() {
					// Exercise concurrent RemoveConn during lock-free Close().
					p.RemoveConn(hook)
				},
			}
			servers[i] = hook
		}

		var wg sync.WaitGroup
		for i := range workers {
			conn := servers[i]
			peer := peers[i]
			wg.Go(func() {
				p.Handle(t.Context(), &ConnectionInfo{Conn: conn})
			})
			if i%3 == 0 {
				// Simulate peer-initiated EOF triggering readLoopServer's onClose -> RemoveConn
				// concurrently with plugin Close.
				wg.Go(func() {
					_ = peer.Close()
				})
			}
		}
		wg.Go(func() { _ = p.Close() })
		wg.Go(func() { _ = p.Close() })

		wg.Wait()
		require.NoError(t, p.Close())

		// Every server conn handed to Handle must end up closed (either rejected
		// after Close or closed by Close's snapshot), unblocking remaining peers.
		buf := make([]byte, 1)
		for i, peer := range peers {
			if i%3 != 0 {
				_, err := peer.Read(buf)
				require.Error(t, err, "peer %d should observe closed server conn", i)
				_ = peer.Close()
			}
		}

		require.NoError(t, ctrl.Stop())

		p.mu.Lock()
		require.True(t, p.closed)
		require.Nil(t, p.conns)
		p.mu.Unlock()
	}
}

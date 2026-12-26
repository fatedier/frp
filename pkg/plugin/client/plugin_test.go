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
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type closeTrackingConn struct {
	net.Conn
	closeCount atomic.Int32
}

func (c *closeTrackingConn) Close() error {
	c.closeCount.Add(1)
	return nil
}

func TestListenerCloseDrainsQueuedConnsAndRejectsSubsequentOps(t *testing.T) {
	ln := NewProxyListener()

	acceptedConn := &closeTrackingConn{}
	queued1 := &closeTrackingConn{}
	queued2 := &closeTrackingConn{}

	require.NoError(t, ln.PutConn(acceptedConn))
	require.NoError(t, ln.PutConn(queued1))
	require.NoError(t, ln.PutConn(queued2))

	got, err := ln.Accept()
	require.NoError(t, err)
	require.Same(t, acceptedConn, got)

	require.NoError(t, ln.Close())
	require.NoError(t, ln.Close()) // idempotent

	require.Equal(t, int32(0), acceptedConn.closeCount.Load())
	require.Equal(t, int32(1), queued1.closeCount.Load())
	require.Equal(t, int32(1), queued2.closeCount.Load())

	lateConn := &closeTrackingConn{}
	require.ErrorIs(t, ln.PutConn(lateConn), net.ErrClosed)
	// Caller retains ownership when PutConn returns an error.
	require.Equal(t, int32(0), lateConn.closeCount.Load())

	got, err = ln.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
	require.Nil(t, got)
}

func TestListenerBlockedPutConnAndAcceptUnblockOnClose(t *testing.T) {
	t.Run("BlockedPutConnOnFullQueue", func(t *testing.T) {
		ln := NewProxyListener()
		queued := make([]*closeTrackingConn, cap(ln.conns))
		for i := range queued {
			queued[i] = &closeTrackingConn{}
			require.NoError(t, ln.PutConn(queued[i]))
		}

		blockedConn := &closeTrackingConn{}
		putEntered := make(chan struct{})
		putErrCh := make(chan error, 1)
		go func() {
			close(putEntered)
			putErrCh <- ln.PutConn(blockedConn)
		}()

		<-putEntered
		// Ensure PutConn is blocked on the full queue rather than returning immediately.
		select {
		case err := <-putErrCh:
			t.Fatalf("PutConn returned unexpectedly while queue was full: %v", err)
		case <-time.After(10 * time.Millisecond):
		}

		require.NoError(t, ln.Close())

		select {
		case err := <-putErrCh:
			require.ErrorIs(t, err, net.ErrClosed)
		case <-time.After(time.Second):
			t.Fatal("blocked PutConn did not unblock after Close")
		}

		for i, c := range queued {
			require.Equal(t, int32(1), c.closeCount.Load(), "queued conn %d should be closed once", i)
		}
		require.Equal(t, int32(0), blockedConn.closeCount.Load(), "rejected conn stays owned by caller")
	})

	t.Run("BlockedAcceptOnEmptyQueue", func(t *testing.T) {
		ln := NewProxyListener()
		acceptErrCh := make(chan error, 1)
		go func() {
			_, err := ln.Accept()
			acceptErrCh <- err
		}()

		require.NoError(t, ln.Close())

		select {
		case err := <-acceptErrCh:
			require.ErrorIs(t, err, net.ErrClosed)
		case <-time.After(time.Second):
			t.Fatal("blocked Accept did not unblock after Close")
		}
	})
}

func TestListenerConcurrentPutAcceptCloseExactOwnership(t *testing.T) {
	const (
		iterations = 20
		producers  = 8
		perWorker  = 16
	)

	for range iterations {
		ln := NewProxyListener()
		conns := make([]*closeTrackingConn, producers*perWorker)
		for i := range conns {
			conns[i] = &closeTrackingConn{}
		}

		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_ = conn.Close()
			}
		})

		for p := range producers {
			base := p * perWorker
			wg.Go(func() {
				for i := range perWorker {
					c := conns[base+i]
					if err := ln.PutConn(c); err != nil {
						_ = c.Close()
					}
				}
			})
		}

		// Close concurrently from two goroutines while producers and consumer race.
		wg.Go(func() { _ = ln.Close() })
		wg.Go(func() { _ = ln.Close() })

		wg.Wait()

		for i, c := range conns {
			require.Equal(t, int32(1), c.closeCount.Load(), "conn %d must be closed exactly once", i)
		}
	}
}

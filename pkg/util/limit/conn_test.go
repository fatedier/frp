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

package limit

import (
	"context"
	"net"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	netpkg "github.com/fatedier/frp/pkg/util/net"
)

func TestConnCloseInterruptsWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		defer peer.Close()
		limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
		require.True(t, limiter.Allow())
		conn := NewConn(raw, limiter)

		buf := make([]byte, 1)
		var nr, nw int
		var readErr, writeErr error
		go func() { nr, readErr = conn.Read(buf) }()
		go func() { nw, writeErr = conn.Write([]byte("x")) }()
		_, err := peer.Write([]byte("y"))
		require.NoError(t, err)
		synctest.Wait()
		// Both directions have reserved a token and are waiting for it.
		require.Equal(t, -2.0, limiter.Tokens())

		now := time.Now()
		require.NoError(t, conn.Close())
		synctest.Wait()
		require.Equal(t, now, time.Now())
		require.ErrorIs(t, readErr, context.Canceled)
		require.Equal(t, 1, nr)
		require.Equal(t, "y", string(buf))
		require.ErrorIs(t, writeErr, context.Canceled)
		require.Zero(t, nw)
	})
}

func TestCompressedConnCloseInterruptsLimitedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		defer peer.Close()
		limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
		require.True(t, limiter.Allow())
		encrypted, err := netpkg.WithEncryptionConn(NewConn(raw, limiter), []byte("test-key"))
		require.NoError(t, err)
		conn := netpkg.WithCompressionConn(encrypted)

		var readErr error
		go func() { _, readErr = conn.Read(make([]byte, 1)) }()
		// The first byte of the IV is enough to block the underlying read in WaitN.
		_, err = peer.Write([]byte{1})
		require.NoError(t, err)
		synctest.Wait()
		require.Equal(t, -1.0, limiter.Tokens())

		now := time.Now()
		require.NoError(t, conn.Close())
		synctest.Wait()
		require.Equal(t, now, time.Now())
		require.ErrorIs(t, readErr, context.Canceled)
	})
}

func TestConnNilLimiter(t *testing.T) {
	raw, peer := net.Pipe()
	defer raw.Close()
	defer peer.Close()
	require.Same(t, raw, NewConn(raw, nil))
}

func TestConnInvalidBurst(t *testing.T) {
	for _, burst := range []int{0, -1} {
		raw, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		conn := NewConn(raw, rate.NewLimiter(1, burst))
		t.Cleanup(func() { conn.Close() })
		for _, op := range []func([]byte) (int, error){conn.Read, conn.Write} {
			n, err := op(nil)
			require.Zero(t, n)
			require.NoError(t, err)
			n, err = op([]byte{1})
			require.Zero(t, n)
			require.EqualError(t, err, "invalid limiter burst: "+strconv.Itoa(burst))
		}
	}
}

func TestConnChunksAtBurst(t *testing.T) {
	raw, peer := net.Pipe()
	writer := NewConn(raw, rate.NewLimiter(rate.Inf, 3))
	reader := NewConn(peer, rate.NewLimiter(rate.Inf, 2))
	defer writer.Close()
	defer reader.Close()
	require.NoError(t, writer.SetWriteDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(5*time.Second)))

	done := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("abcde"))
		done <- err
	}()
	// net.Pipe preserves the boundary between the two writes.
	for _, want := range []string{"ab", "c", "de"} {
		buf := make([]byte, 5)
		n, err := reader.Read(buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf[:n]))
	}
	require.NoError(t, <-done)
}

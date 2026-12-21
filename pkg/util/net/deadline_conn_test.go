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

package net

import (
	"errors"
	"io"
	stdnet "net"
	"os"
	"testing"
	"time"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"
)

// newCompressedPipe returns a ReadDeadlineConn over a compressed stream and the
// compressed peer stream that writes to it.
func newCompressedPipe(t *testing.T) (*ReadDeadlineConn, io.ReadWriteCloser) {
	t.Helper()
	local, remote := stdnet.Pipe()
	conn := NewReadDeadlineConn(WrapReadWriteCloserToConn(libio.WithCompression(local), local))
	peer := libio.WithCompression(remote)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peer.Close()
	})
	return conn, peer
}

func requireTimeout(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	var netErr stdnet.Error
	require.True(t, errors.As(err, &netErr))
	require.True(t, netErr.Timeout())
}

func TestReadDeadlineConnInterruptedReadKeepsStreamUsable(t *testing.T) {
	conn, peer := newCompressedPipe(t)

	// Interrupt a pending read the way net/http does on hijack and at the end
	// of a request: set a past deadline, wait for the read to fail, clear it.
	errCh := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 16))
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, conn.SetReadDeadline(time.Unix(1, 0)))
	select {
	case err := <-errCh:
		requireTimeout(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pending read was not interrupted by the read deadline")
	}
	require.NoError(t, conn.SetReadDeadline(time.Time{}))

	go func() {
		_, _ = peer.Write([]byte("hello"))
	}()
	buf := make([]byte, 16)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "hello", string(buf[:n]))
}

func TestReadDeadlineConnFutureDeadline(t *testing.T) {
	conn, peer := newCompressedPipe(t)

	start := time.Now()
	deadline := start.Add(50 * time.Millisecond)
	require.NoError(t, conn.SetDeadline(deadline))
	_, err := conn.Read(make([]byte, 16))
	requireTimeout(t, err)
	require.False(t, time.Now().Before(deadline), "read returned before the deadline")

	// Reads keep failing while the deadline is in the past.
	_, err = conn.Read(make([]byte, 16))
	requireTimeout(t, err)

	require.NoError(t, conn.SetDeadline(time.Time{}))
	go func() {
		_, _ = peer.Write([]byte("after deadline"))
	}()
	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "after deadline", string(buf[:n]))
}

func TestReadDeadlineConnShortReads(t *testing.T) {
	conn, peer := newCompressedPipe(t)

	go func() {
		_, _ = peer.Write([]byte("abcdefgh"))
		_ = peer.Close()
	}()

	var got []byte
	buf := make([]byte, 3)
	for {
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
	}
	require.Equal(t, "abcdefgh", string(got))
}

func TestReadDeadlineConnCloseUnblocksRead(t *testing.T) {
	conn, _ := newCompressedPipe(t)

	errCh := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 16))
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, conn.Close())
	select {
	case err := <-errCh:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pending read was not unblocked by Close")
	}
}

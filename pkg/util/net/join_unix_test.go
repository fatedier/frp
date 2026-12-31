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

//go:build unix

package net

import (
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRawDemandReaderReleasesIdleBuffer(t *testing.T) {
	src, peer := tcpPair(t)
	r, ok := newDemandReader(src).(*rawDemandReader)
	require.True(t, ok)
	defer r.release()

	poll := func() (done bool) {
		require.NoError(t, r.conn.Control(func(fd uintptr) { done = r.tryRead(fd) }))
		return done
	}
	require.False(t, poll())
	require.Nil(t, r.buf)

	_, err := peer.Write([]byte("data"))
	require.NoError(t, err)
	data, err := r.next()
	require.NoError(t, err)
	require.Equal(t, "data", string(data))

	require.False(t, poll())
	require.Nil(t, r.buf)

	require.NoError(t, src.SetReadDeadline(time.Now().Add(-time.Second)))
	_, err = r.next()
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, src.SetReadDeadline(time.Time{}))

	require.NoError(t, peer.Close())
	_, err = r.next()
	require.ErrorIs(t, err, io.EOF)

	require.NoError(t, src.Close())
	_, err = r.next()
	require.Error(t, err)
}

// A reset must not look like a normal end of the data.
func TestRawDemandReaderReportsReset(t *testing.T) {
	src, peer := tcpPair(t)
	r := newDemandReader(src)
	defer r.release()

	require.NoError(t, peer.(*net.TCPConn).SetLinger(0))
	require.NoError(t, peer.Close())
	_, err := r.next()
	require.ErrorIs(t, err, syscall.ECONNRESET)
}

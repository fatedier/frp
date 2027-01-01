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
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fatedier/yamux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/util/limit"
)

func TestNewYamuxConfig(t *testing.T) {
	for _, tc := range []struct {
		interval, wantTimeout time.Duration
		wantErr               string
	}{
		{time.Second, time.Second, ""},
		{5 * time.Second, 5 * time.Second, ""},
		{10 * time.Second, 0, ""},
		{30 * time.Second, 0, ""},
		{0, 0, "keep-alive interval must be positive"},
		{-time.Second, 0, ""}, // Yamux rejects zero intervals but accepts negative ones.
	} {
		t.Run(tc.interval.String(), func(t *testing.T) {
			cfg := NewYamuxConfig(tc.interval, io.Discard)
			require.Equal(t, tc.interval, cfg.KeepAliveInterval)
			require.Equal(t, tc.wantTimeout, cfg.KeepAliveTimeout)
			require.Equal(t, 10*time.Second, cfg.ConnectionWriteTimeout)
			require.Equal(t, 5*time.Minute, cfg.StreamCloseTimeout)
			err := yamux.VerifyConfig(cfg)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestYamuxKeepAliveTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := NewYamuxConfig(time.Second, io.Discard)
		require.Equal(t, 10*time.Second, cfg.ConnectionWriteTimeout)
		conn, peer := net.Pipe()
		defer peer.Close()
		start := time.Now()
		session, err := yamux.Client(conn, cfg)
		require.NoError(t, err)
		defer session.Close()

		// Discard the initial RTT probe and the first periodic Ping without replying.
		require.NoError(t, peer.SetReadDeadline(start.Add(cfg.ConnectionWriteTimeout)))
		_, err = io.Copy(io.Discard, peer)
		require.NoError(t, err)
		require.Equal(t, 2*time.Second, time.Since(start))
		_, err = session.AcceptStream()
		require.ErrorIs(t, err, yamux.ErrKeepAliveTimeout)
	})
}

func TestStreamConnRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name              string
		encrypt, compress bool
	}{
		{"encryption", true, false},
		{"compression", false, true},
		{"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrap := func(raw net.Conn) net.Conn {
				conn := raw
				if tc.encrypt {
					var err error
					conn, err = WithEncryptionConn(conn, []byte("test-key"))
					require.NoError(t, err)
				}
				if tc.compress {
					conn = WithCompressionConn(conn)
				}
				require.Equal(t, raw.LocalAddr(), conn.LocalAddr())
				require.Equal(t, raw.RemoteAddr(), conn.RemoteAddr())
				require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
				return conn
			}
			left, right := net.Pipe()
			client, server := wrap(left), wrap(right)
			defer client.Close()
			defer server.Close()

			// Exercise concurrent calls in each direction, including encryption alone.
			var wg sync.WaitGroup
			send := func(from, to net.Conn, payload string) {
				wg.Go(func() {
					n, err := io.WriteString(from, payload)
					assert.NoError(t, err)
					assert.Equal(t, len(payload), n)
				})
				wg.Go(func() {
					buf := make([]byte, len(payload))
					_, err := io.ReadFull(to, buf)
					assert.NoError(t, err)
					assert.Equal(t, payload, string(buf))
				})
			}
			for range 2 {
				send(client, server, "request")
				send(server, client, "response")
			}
			wg.Wait()
			require.NoError(t, client.Close())
			_, err := server.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

type streamCloseErrorConn struct {
	net.Conn
	closes atomic.Int32
	err    error
}

func (c *streamCloseErrorConn) Close() error {
	c.closes.Add(1)
	_ = c.Conn.Close()
	return c.err
}

func TestCompressionConnConcurrentClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		defer peer.Close()
		transport := &streamCloseErrorConn{Conn: raw, err: errors.New("close failed")}
		conn := WithCompressionConn(transport)
		ioDone := make(chan error, 2)
		go func() {
			_, err := conn.Read(make([]byte, 1))
			ioDone <- err
		}()
		go func() {
			_, err := conn.Write([]byte("blocked"))
			ioDone <- err
		}()
		synctest.Wait()
		require.Empty(t, ioDone)

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := conn.Close(); !errors.Is(err, transport.err) {
					t.Errorf("unexpected close error: %v", err)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, transport.closes.Load())
		for range 2 {
			require.ErrorIs(t, <-ioDone, io.ErrClosedPipe)
		}
	})
}

func TestCompressionConnAfterRecycle(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	conn := WithCompressionConn(raw)
	require.NoError(t, conn.Close())

	// Even empty operations must hit the recycled handle, without touching the transport.
	for _, p := range [][]byte{nil, {1}} {
		n, err := conn.Read(p)
		require.Zero(t, n)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		n, err = conn.Write(p)
		require.Zero(t, n)
		require.ErrorIs(t, err, io.ErrClosedPipe)
	}
}

type writeOnCloseConn struct{ net.Conn }

func (c writeOnCloseConn) Close() error {
	defer c.Conn.Close()
	_, err := c.Write([]byte{1})
	return err
}

func TestCompressionConnDeadlinesDuringClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		defer peer.Close()
		conn := WithCompressionConn(writeOnCloseConn{raw})
		readDone := make(chan error, 1)
		go func() {
			_, err := conn.Read(make([]byte, 1))
			readDone <- err
		}()
		synctest.Wait()
		require.Empty(t, readDone)

		closeDone := make(chan error, 1)
		go func() { closeDone <- conn.Close() }()
		synctest.Wait() // The transport is still writing its closing frame.
		require.Empty(t, closeDone)
		require.Len(t, readDone, 1)
		require.ErrorIs(t, <-readDone, io.ErrClosedPipe)
		require.ErrorIs(t, conn.SetReadDeadline(time.Time{}), net.ErrClosed)
		require.ErrorIs(t, conn.SetDeadline(time.Now().Add(time.Hour)), net.ErrClosed)
		require.ErrorIs(t, conn.SetWriteDeadline(time.Time{}), net.ErrClosed)

		_, err := peer.Read(make([]byte, 1))
		require.NoError(t, err)
		require.NoError(t, <-closeDone)
	})
}

func newYamuxStreamPair(t *testing.T) (*yamux.Stream, *yamux.Stream, uint32) {
	t.Helper()
	cfg := NewYamuxConfig(30*time.Second, io.Discard)
	cfg.EnableKeepAlive = false
	cfg.StreamCloseTimeout = 2 * time.Second
	left, right := net.Pipe()
	client, err := yamux.Client(left, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	server, err := yamux.Server(right, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	stream, err := client.OpenStream()
	require.NoError(t, err)
	peer, err := server.AcceptStream()
	require.NoError(t, err)
	return stream, peer, cfg.InitialStreamWindowSize
}

// Signal once the codec holds its I/O lock and has reached the stream.
type yamuxIOObserver struct {
	net.Conn
	started func()
}

func (c *yamuxIOObserver) Read(p []byte) (int, error) {
	c.started()
	return c.Conn.Read(p)
}

func (c *yamuxIOObserver) Write(p []byte) (int, error) {
	c.started()
	return c.Conn.Write(p)
}

func TestCompressionConnYamuxClose(t *testing.T) {
	for _, tc := range []struct {
		name       string
		layered    bool
		blockWrite bool
	}{
		{name: "read"},
		{name: "limited-encrypted-read", layered: true},
		{name: "flow-controlled-write", blockWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, peer, initialWindow := newYamuxStreamPair(t)
			defer peer.Close()
			if tc.blockWrite {
				// The peer never reads, so the window cannot grow beyond its initial size.
				_, err := stream.Write(make([]byte, initialWindow))
				require.NoError(t, err)
			}
			started := make(chan struct{})
			var transport net.Conn = &yamuxIOObserver{Conn: stream, started: sync.OnceFunc(func() { close(started) })}
			if tc.layered {
				limited := limit.NewConn(transport, limit.NewBandwidthLimiter(1<<20))
				var err error
				transport, err = WithEncryptionConn(limited, []byte("test-key"))
				require.NoError(t, err)
			}
			conn := WithCompressionConn(transport)
			op := conn.Read
			if tc.blockWrite {
				op = conn.Write
			}
			done := make(chan error, 1)
			go func() {
				_, err := op([]byte{1})
				done <- err
			}()
			<-started

			start := time.Now()
			require.NoError(t, conn.Close())
			require.Error(t, <-done)
			require.Less(t, time.Since(start), 500*time.Millisecond)
			_, err := conn.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.ErrClosedPipe)
			_, err = conn.Write([]byte{1})
			require.ErrorIs(t, err, io.ErrClosedPipe)
		})
	}
}

func TestCompressionConnYamuxGracefulClose(t *testing.T) {
	left, right, _ := newYamuxStreamPair(t)
	conn, peer := WithCompressionConn(left), WithCompressionConn(right)
	defer peer.Close()
	_, err := io.WriteString(conn, "payload")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	got, err := io.ReadAll(peer)
	require.NoError(t, err)
	require.Equal(t, "payload", string(got))
}

func TestWithRemoteAddr(t *testing.T) {
	raw, peer := net.Pipe()
	defer raw.Close()
	defer peer.Close()
	require.Same(t, raw, WithRemoteAddr(raw, nil))
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
	conn := WithRemoteAddr(raw, addr)
	require.Same(t, addr, conn.RemoteAddr())
	require.Equal(t, raw.LocalAddr(), conn.LocalAddr())
	require.NotEqual(t, addr, raw.RemoteAddr())
	require.NoError(t, conn.Close())
	_, err := peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

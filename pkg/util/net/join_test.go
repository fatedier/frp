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
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	libnet "github.com/fatedier/golib/net"
	quic "github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/transport"
)

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	dialed, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	accepted, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() {
		dialed.Close()
		accepted.Close()
	})
	return dialed, accepted
}

func yamuxPair(t *testing.T) (net.Conn, net.Conn) {
	left, right, _ := newYamuxStreamPair(t)
	return left, right
}

func encryptedPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	left, right := yamuxPair(t)
	key := []byte("key")
	left, err := WithEncryptionConn(left, key)
	require.NoError(t, err)
	right, err = WithEncryptionConn(right, key)
	require.NoError(t, err)
	return left, right
}

func compressedPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	left, right := yamuxPair(t)
	return WithCompressionConn(left), WithCompressionConn(right)
}

func quicPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	serverTLS, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	serverTLS.NextProtos = []string{"frp"}
	ln, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTLS := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"frp"}}
	client, err := quic.DialAddr(ctx, ln.Addr().String(), clientTLS, nil)
	require.NoError(t, err)
	server, err := ln.Accept(ctx)
	require.NoError(t, err)

	opened, err := client.OpenStreamSync(ctx)
	require.NoError(t, err)
	// The peer sees the stream once it carries data.
	_, err = opened.Write([]byte{0})
	require.NoError(t, err)
	accepted, err := server.AcceptStream(ctx)
	require.NoError(t, err)
	_, err = io.ReadFull(accepted, make([]byte, 1))
	require.NoError(t, err)
	return QuicStreamToNetConn(opened, client), QuicStreamToNetConn(accepted, server)
}

// Relay both directions at once with pauses, so that readers wait both with
// and without data already buffered.
func TestJoinTransfersData(t *testing.T) {
	for name, pair := range map[string]func(*testing.T) (net.Conn, net.Conn){
		"tcp":        tcpPair,
		"yamux":      yamuxPair,
		"encrypted":  encryptedPair,
		"compressed": compressedPair,
		"quic":       quicPair,
		"pipe": func(t *testing.T) (net.Conn, net.Conn) {
			left, right := net.Pipe()
			return left, right
		},
	} {
		t.Run(name, func(t *testing.T) {
			user, frontend := tcpPair(t)
			backend, service := pair(t)
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				Join(frontend, backend)
			}()

			deadline := time.Now().Add(30 * time.Second)
			for _, c := range []net.Conn{user, service} {
				require.NoError(t, c.SetDeadline(deadline))
			}
			var wg sync.WaitGroup
			exchange := func(from, to net.Conn) {
				data := make([]byte, 1<<20)
				for i := range data {
					data[i] = byte(rand.Uint32())
				}
				wg.Go(func() {
					for rest := data; len(rest) > 0; {
						n := min(1+rand.IntN(2*joinBufferSize), len(rest))
						if _, err := from.Write(rest[:n]); err != nil {
							t.Errorf("write: %v", err)
							return
						}
						rest = rest[n:]
						if rand.IntN(4) == 0 {
							time.Sleep(time.Millisecond)
						}
					}
				})
				wg.Go(func() {
					got := make([]byte, len(data))
					if _, err := io.ReadFull(to, got); err != nil {
						t.Errorf("read: %v", err)
					} else if !bytes.Equal(got, data) {
						t.Error("received data differs")
					}
				})
			}
			exchange(user, service)
			exchange(service, user)
			wg.Wait()

			require.NoError(t, user.Close())
			select {
			case <-joined:
			case <-time.After(10 * time.Second):
				t.Fatal("Join did not return after a side closed")
			}
			_, err := service.Read(make([]byte, 1))
			require.Error(t, err)
		})
	}
}

// An idle direction must wait without a buffer, whatever wraps the stream.
func TestStreamDemandReaderWaitsWithoutBuffer(t *testing.T) {
	for name, pair := range map[string]func(*testing.T) (net.Conn, net.Conn){
		"yamux":     yamuxPair,
		"encrypted": encryptedPair,
		"quic":      quicPair,
	} {
		t.Run(name, func(t *testing.T) {
			src, peer := pair(t)
			require.NoError(t, src.SetReadDeadline(time.Now().Add(10*time.Second)))
			conn := WrapStatsConn(src, nil)
			r := &streamDemandReader{}
			defer r.release()
			// Reports at the start of each read if a buffer is held.
			reads := make(chan bool, 10)
			r.src = readerFunc(func(p []byte) (int, error) {
				reads <- r.buf != nil
				return conn.Read(p)
			})

			// The second round starts with the buffer of the first one.
			for range 2 {
				type result struct {
					data []byte
					err  error
				}
				done := make(chan result, 1)
				go func() {
					data, err := r.next()
					done <- result{data, err}
				}()
				require.False(t, <-reads, "waits with a buffer")
				select {
				case <-reads:
					t.Fatal("took a buffer before data arrived")
				case <-time.After(50 * time.Millisecond):
				}

				_, err := peer.Write([]byte("data"))
				require.NoError(t, err)
				got := <-done
				require.NoError(t, got.err)
				require.Equal(t, "data", string(got.data))
				require.True(t, <-reads)
			}
		})
	}
}

func TestCopyOnDemand(t *testing.T) {
	errTest := errors.New("test")
	data := bytes.Repeat([]byte("0123456789abcdef"), joinBufferSize/8)
	for name, tc := range map[string]struct {
		src     io.Reader
		want    []byte
		wantErr error
	}{
		"empty":                 {src: bytes.NewReader(nil)},
		"one byte reads":        {src: iotest.OneByteReader(bytes.NewReader(data[:100])), want: data[:100]},
		"several buffers":       {src: bytes.NewReader(data), want: data},
		"data with EOF":         {src: &dataWithEOF{data: data[:100]}, want: data[:100]},
		"error":                 {src: iotest.ErrReader(errTest), wantErr: errTest},
		"data before the error": {src: io.MultiReader(bytes.NewReader(data), iotest.ErrReader(errTest)), want: data, wantErr: errTest},
	} {
		t.Run(name, func(t *testing.T) {
			var got bytes.Buffer
			require.ErrorIs(t, copyOnDemand(&got, tc.src), tc.wantErr)
			require.True(t, bytes.Equal(tc.want, got.Bytes()))
		})
	}

	require.ErrorIs(t, copyOnDemand(stubWriter{n: 1}, bytes.NewReader(data)), io.ErrShortWrite)
	require.ErrorIs(t, copyOnDemand(stubWriter{err: errTest}, bytes.NewReader(data)), errTest)
}

// Data read ahead by a SharedConn must come first, then the socket is used directly.
func TestCopyOnDemandSharedConn(t *testing.T) {
	for _, peeked := range []int{0, 5, joinBufferSize, joinBufferSize + 5} {
		t.Run(strconv.Itoa(peeked), func(t *testing.T) {
			src, peer := tcpPair(t)
			data := bytes.Repeat([]byte("0123456789abcdef"), joinBufferSize/4)
			go func() {
				_, _ = peer.Write(data)
				_ = peer.Close()
			}()
			shared, ahead := libnet.NewSharedConn(src)
			_, err := io.ReadFull(ahead, make([]byte, peeked))
			require.NoError(t, err)

			r := newDemandReader(NewContextConn(t.Context(), shared))
			defer r.release()
			var got bytes.Buffer
			for {
				chunk, err := r.next()
				got.Write(chunk)
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
			}
			require.True(t, bytes.Equal(data, got.Bytes()))
			if peeked%joinBufferSize != 0 {
				require.Nil(t, r.(*sharedDemandReader).conn)
			}
		})
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// dataWithEOF returns io.EOF together with its data.
type dataWithEOF struct{ data []byte }

func (r *dataWithEOF) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

type stubWriter struct {
	n   int
	err error
}

func (w stubWriter) Write([]byte) (int, error) { return w.n, w.err }

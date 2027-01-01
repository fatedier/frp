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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	libio "github.com/fatedier/golib/io"
	libnet "github.com/fatedier/golib/net"
	"github.com/fatedier/yamux"
	quic "github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/util/limit"
)

func newLoopbackTCPPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	acceptedCh := make(chan net.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			errCh <- acceptErr
			return
		}
		acceptedCh <- conn
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	select {
	case acceptErr := <-errCh:
		require.NoError(t, acceptErr)
	case server := <-acceptedCh:
		t.Cleanup(func() { _ = server.Close() })
		return client.(*net.TCPConn), server.(*net.TCPConn)
	}
	return nil, nil
}

type failAfterBytesConn struct {
	net.Conn
	data   []byte
	err    error
	sent   bool
	closed atomic.Bool
}

func (c *failAfterBytesConn) Read(p []byte) (int, error) {
	if !c.sent && len(c.data) > 0 {
		n := copy(p, c.data)
		c.data = c.data[n:]
		if len(c.data) == 0 {
			c.sent = true
		}
		return n, nil
	}
	return 0, c.err
}

func (c *failAfterBytesConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func (c *failAfterBytesConn) Close() error {
	c.closed.Store(true)
	return nil
}

func TestJoinCleanEOFDeliversCleanFIN(t *testing.T) {
	clientTCP, serverTCP := newLoopbackTCPPair(t)
	streamLeft, streamRight, _ := newYamuxStreamPair(t)
	defer streamRight.Close()

	joinDone := make(chan struct{})
	var inCount, outCount int64
	go func() {
		defer close(joinDone)
		inCount, outCount, _ = Join(streamRight, serverTCP)
	}()

	payload := bytes.Repeat([]byte("ok"), 32*1024)
	_, err := streamLeft.Write(payload)
	require.NoError(t, err)
	require.NoError(t, streamLeft.Close())

	require.NoError(t, clientTCP.SetReadDeadline(time.Now().Add(2*time.Second)))
	got, err := io.ReadAll(clientTCP)
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.NoError(t, clientTCP.Close())

	<-joinDone
	require.Zero(t, inCount)
	require.EqualValues(t, len(payload), outCount)
}

func TestJoinAbortsTCPDestinationOnReadError(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(*net.TCPConn, *atomic.Bool) io.ReadWriteCloser
	}{
		{
			name: "raw-tcp",
			wrap: func(c *net.TCPConn, _ *atomic.Bool) io.ReadWriteCloser { return c },
		},
		{
			name: "context-shared-tcp",
			wrap: func(c *net.TCPConn, _ *atomic.Bool) io.ReadWriteCloser {
				sc, _ := libnet.NewSharedConn(c)
				return NewContextConn(context.Background(), sc)
			},
		},
		{
			name: "wrapped-rwc-tcp",
			wrap: func(c *net.TCPConn, _ *atomic.Bool) io.ReadWriteCloser {
				return WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(c, c, c.Close), c)
			},
		},
		{
			name: "stats-wrapped-tcp",
			wrap: func(c *net.TCPConn, closed *atomic.Bool) io.ReadWriteCloser {
				return WrapStatsConn(c, nil, WithStatsCloseFunc(func() { closed.Store(true) }))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientTCP, serverTCP := newLoopbackTCPPair(t)
			var statsClosed atomic.Bool
			dst := tc.wrap(serverTCP, &statsClosed)

			src := &failAfterBytesConn{
				data: bytes.Repeat([]byte("x"), 16*1024),
				err:  yamux.ErrConnectionReset,
			}

			joinDone := make(chan []error, 1)
			go func() {
				_, _, errs := Join(src, dst)
				joinDone <- errs
			}()

			errs := <-joinDone
			require.NotEmpty(t, errs)
			require.True(t, src.closed.Load())
			if tc.name == "stats-wrapped-tcp" {
				require.True(t, statsClosed.Load())
			}

			require.NoError(t, clientTCP.SetReadDeadline(time.Now().Add(2*time.Second)))
			_, readErr := io.ReadAll(clientTCP)
			require.Error(t, readErr, "client must receive TCP reset instead of clean EOF")
		})
	}
}

func TestJoinAbortsYamuxDestinationOnTCPReset(t *testing.T) {
	for _, tc := range []struct {
		name    string
		layered bool
	}{
		{name: "raw-yamux"},
		{name: "layered-yamux", layered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backendTCP, localTCP := newLoopbackTCPPair(t)
			streamLeft, streamRight, _ := newYamuxStreamPair(t)
			defer streamRight.Close()

			var dst net.Conn = streamLeft
			if tc.layered {
				limited := limit.NewConn(dst, limit.NewBandwidthLimiter(10<<20))
				enc, err := WithEncryptionConn(limited, []byte("test-key"))
				require.NoError(t, err)
				dst = WithCompressionConn(enc)
			}

			joinDone := make(chan struct{})
			go func() {
				defer close(joinDone)
				Join(localTCP, dst)
			}()

			_, err := backendTCP.Write([]byte("partial-response"))
			require.NoError(t, err)
			require.NoError(t, backendTCP.SetLinger(0))
			require.NoError(t, backendTCP.Close())

			<-joinDone

			require.NoError(t, streamRight.SetReadDeadline(time.Now().Add(2*time.Second)))
			_, err = io.ReadAll(streamRight)
			require.ErrorIs(t, err, yamux.ErrConnectionReset)
		})
	}
}

type writeFailConn struct {
	net.Conn
	writeErr error
	readDone chan struct{}
}

func (c *writeFailConn) Read(p []byte) (int, error) {
	<-c.readDone
	return 0, net.ErrClosed
}

func (c *writeFailConn) Write(p []byte) (int, error) {
	return 0, c.writeErr
}

func (c *writeFailConn) Close() error {
	select {
	case <-c.readDone:
	default:
		close(c.readDone)
	}
	return nil
}

func TestJoinWriteErrorDoesNotAbortSource(t *testing.T) {
	streamLeft, streamRight, _ := newYamuxStreamPair(t)
	defer streamRight.Close()

	// Pre-buffer data from streamLeft -> streamRight, plus trigger a write error
	// on the reverse direction (streamRight -> dst).
	_, err := io.WriteString(streamLeft, "buffered-for-peer")
	require.NoError(t, err)
	_, err = io.WriteString(streamRight, "trigger-write-fail")
	require.NoError(t, err)

	dst := &writeFailConn{
		writeErr: errors.New("broken pipe"),
		readDone: make(chan struct{}),
	}

	// Join must close streamLeft gracefully (FIN, not RST) when dst.Write fails,
	// so streamRight can still drain data that was already buffered.
	_, _, errs := Join(dst, streamLeft)
	require.NotEmpty(t, errs)

	require.NoError(t, streamRight.SetReadDeadline(time.Now().Add(2*time.Second)))
	got, err := io.ReadAll(streamRight)
	require.NoError(t, err)
	require.Equal(t, "buffered-for-peer", string(got))
}

func TestJoinAbortsTLSDestinationWithoutCloseNotify(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}

	clientTCP, serverTCP := newLoopbackTCPPair(t)
	clientTLS := tls.Client(clientTCP, &tls.Config{InsecureSkipVerify: true})
	serverTLS := tls.Server(serverTCP, &tls.Config{Certificates: []tls.Certificate{cert}})

	handshakeErr := make(chan error, 1)
	go func() { handshakeErr <- serverTLS.Handshake() }()
	require.NoError(t, clientTLS.Handshake())
	require.NoError(t, <-handshakeErr)

	src := &failAfterBytesConn{
		data: []byte("partial-tls-payload"),
		err:  yamux.ErrConnectionReset,
	}

	joinDone := make(chan struct{})
	go func() {
		defer close(joinDone)
		Join(src, serverTLS)
	}()
	<-joinDone

	require.NoError(t, clientTLS.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, readErr := io.ReadAll(clientTLS)
	require.Error(t, readErr, "TLS peer must receive a transport error instead of clean EOF from close_notify")
}

func newLoopbackQuicStreamPair(t *testing.T) (net.Conn, *quic.Stream) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"frp-join-test"},
	}
	clientTLS := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"frp-join-test"},
	}

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })

	ln, err := quic.Listen(pc, serverTLS, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	serverStreamCh := make(chan net.Conn, 1)
	serverErrCh := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept(ctx)
		if acceptErr != nil {
			serverErrCh <- acceptErr
			return
		}
		t.Cleanup(func() { _ = conn.CloseWithError(0, "") })
		stream, streamErr := conn.AcceptStream(ctx)
		if streamErr != nil {
			serverErrCh <- streamErr
			return
		}
		serverStreamCh <- QuicStreamToNetConn(stream, conn)
	}()

	clientConn, err := quic.DialAddr(ctx, ln.Addr().String(), clientTLS, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientConn.CloseWithError(0, "") })

	clientStream, err := clientConn.OpenStreamSync(ctx)
	require.NoError(t, err)
	// Write a byte so the server accepts the newly opened stream.
	_, err = clientStream.Write([]byte("x"))
	require.NoError(t, err)

	select {
	case acceptErr := <-serverErrCh:
		require.NoError(t, acceptErr)
		return nil, nil
	case serverConn := <-serverStreamCh:
		buf := make([]byte, 1)
		_, err = io.ReadFull(serverConn, buf)
		require.NoError(t, err)
		return serverConn, clientStream
	}
}

func TestJoinQuicStreamAbortAndCleanClose(t *testing.T) {
	t.Run("abort-on-read-error", func(t *testing.T) {
		serverStreamConn, clientStream := newLoopbackQuicStreamPair(t)
		defer clientStream.Close()

		src := &failAfterBytesConn{
			data: []byte("partial-quic"),
			err:  yamux.ErrConnectionReset,
		}
		_, _, errs := Join(src, serverStreamConn)
		require.NotEmpty(t, errs)

		require.NoError(t, clientStream.SetReadDeadline(time.Now().Add(2*time.Second)))
		_, readErr := io.ReadAll(clientStream)
		var streamErr *quic.StreamError
		require.ErrorAs(t, readErr, &streamErr)
		require.Equal(t, quic.StreamErrorCode(1), streamErr.ErrorCode)
	})

	t.Run("clean-eof-without-cancel-write", func(t *testing.T) {
		serverStreamConn, clientStream := newLoopbackQuicStreamPair(t)
		defer clientStream.Close()

		const payload = "complete-quic-payload"
		src := &failAfterBytesConn{
			data: []byte(payload),
			err:  io.EOF,
		}
		_, outCount, _ := Join(src, serverStreamConn)
		require.EqualValues(t, len(payload), outCount)

		require.NoError(t, clientStream.SetReadDeadline(time.Now().Add(2*time.Second)))
		got, readErr := io.ReadAll(clientStream)
		require.NoError(t, readErr)
		require.Equal(t, payload, string(got))
	})
}

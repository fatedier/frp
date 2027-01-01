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

package ssh

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"
	cryptossh "golang.org/x/crypto/ssh"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/virtual"
)

func testSSHSigner(t *testing.T) cryptossh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := cryptossh.NewSignerFromKey(key)
	require.NoError(t, err)
	return signer
}

func TestTunnelServerClientErrors(t *testing.T) {
	checkClientError := func(err error) {
		t.Helper()
		require.Error(t, err)
		_, internal := errors.AsType[tunnelServerError](err)
		require.False(t, internal, "unexpected server error: %v", err)
	}

	cfg := &cryptossh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(testSSHSigner(t))
	for _, input := range []string{"", "GET / HTTP/1.0\r\n\r\n", "SSH-2.0-test\r\n"} {
		conn := libio.WrapReadWriteCloser(strings.NewReader(input), io.Discard, nil)
		s, err := NewTunnelServer(netpkg.WrapReadWriteCloserToConn(conn, nil), cfg, nil)
		require.NoError(t, err)
		checkClientError(s.Run())
	}

	s := &TunnelServer{}
	for _, command := range []string{"unknown", "tcp --unknown-flag"} {
		_, _, _, err := s.parseClientAndProxyConfigurer(nil, command)
		checkClientError(err)
	}
	channels := make(chan cryptossh.NewChannel)
	requests := make(chan *cryptossh.Request)
	close(channels)
	close(requests)
	_, _, err := s.waitForwardAddrAndExtraPayload(context.Background(), channels, requests, time.Millisecond)
	checkClientError(err)
}

func TestTunnelServerAuthenticationFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	client, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	require.NoError(t, err)
	defer client.Close()
	server, err := ln.Accept()
	require.NoError(t, err)
	defer server.Close()
	deadline := time.Now().Add(3 * time.Second)
	require.NoError(t, server.SetDeadline(deadline))
	require.NoError(t, client.SetDeadline(deadline))

	host := testSSHSigner(t)
	cfg := &cryptossh.ServerConfig{
		MaxAuthTries: 1,
		PasswordCallback: func(cryptossh.ConnMetadata, []byte) (*cryptossh.Permissions, error) {
			return nil, errors.New("authentication rejected")
		},
	}
	cfg.AddHostKey(host)
	s, err := NewTunnelServer(server, cfg, nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	_, _, _, err = cryptossh.NewClientConn(client, ln.Addr().String(), &cryptossh.ClientConfig{
		User:            "test",
		Auth:            []cryptossh.AuthMethod{cryptossh.Password("invalid")},
		HostKeyCallback: cryptossh.FixedHostKey(host.PublicKey()),
	})
	require.Error(t, err)
	err = <-done
	_, authFailure := errors.AsType[*cryptossh.ServerAuthError](err)
	require.True(t, authFailure, "expected SSH authentication failure, got %v", err)
	_, internal := errors.AsType[tunnelServerError](err)
	require.False(t, internal)
}

func TestTunnelServerSetupError(t *testing.T) {
	cfg := &v1.ClientCommonConfig{}
	cfg.Auth.Method = "unsupported"
	_, cause := virtual.NewClient(virtual.ClientOptions{Common: cfg})
	require.Error(t, cause)
	setup := tunnelServerError{cause}
	for _, err := range []error{setup, fmt.Errorf("setup: %w", setup)} {
		got, ok := errors.AsType[tunnelServerError](err)
		require.True(t, ok)
		require.ErrorIs(t, got, cause)
	}
}

func TestParseExecPayload(t *testing.T) {
	payload := cryptossh.Marshal(&execPayload{Command: "tcp --remote_port 6000"})

	got, ok := parseExecPayload(payload)

	require.True(t, ok)
	require.Equal(t, "tcp --remote_port 6000", got)
}

func TestParseExecPayloadRejectsMalformedPayloads(t *testing.T) {
	overflowLength := make([]byte, 5)
	binary.BigEndian.PutUint32(overflowLength[:4], ^uint32(0))

	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{
			name:    "empty",
			payload: nil,
		},
		{
			name:    "short length prefix",
			payload: []byte{0, 0, 0},
		},
		{
			name:    "declared length exceeds remaining payload",
			payload: []byte{0, 0, 0, 2, 'x'},
		},
		{
			name:    "overflow length",
			payload: overflowLength,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				got string
				ok  bool
			)
			require.NotPanics(t, func() {
				got, ok = parseExecPayload(tc.payload)
			})
			require.False(t, ok)
			require.Empty(t, got)
		})
	}
}

type trackingChannel struct {
	active     atomic.Int32
	concurrent atomic.Bool
}

func (c *trackingChannel) Read([]byte) (int, error) { return 0, io.EOF }

func (c *trackingChannel) Write(p []byte) (int, error) {
	if c.active.Add(1) != 1 {
		c.concurrent.Store(true)
	}
	time.Sleep(time.Millisecond)
	c.active.Add(-1)
	return len(p), nil
}

func (c *trackingChannel) Close() error                                   { return nil }
func (c *trackingChannel) CloseWrite() error                              { return nil }
func (c *trackingChannel) SendRequest(string, bool, []byte) (bool, error) { return false, nil }
func (c *trackingChannel) Stderr() io.ReadWriter                          { return nil }

func TestWriteToClientSerializesChannelWrites(t *testing.T) {
	channel := &trackingChannel{}
	s := &TunnelServer{firstChannel: channel}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			s.writeToClient("message")
		})
	}
	close(start)
	wg.Wait()

	if channel.concurrent.Load() {
		t.Fatal("channel writes were concurrent")
	}
}

type blockingChannel struct {
	closed     atomic.Bool
	closeCh    chan struct{}
	closeOnce  sync.Once
	writeBytes atomic.Int64
}

func newBlockingChannel() *blockingChannel {
	return &blockingChannel{closeCh: make(chan struct{})}
}

func (c *blockingChannel) Read([]byte) (int, error) {
	<-c.closeCh
	return 0, io.EOF
}

func (c *blockingChannel) Write(p []byte) (int, error) {
	c.writeBytes.Add(int64(len(p)))
	return len(p), nil
}

func (c *blockingChannel) Close() error {
	c.closed.Store(true)
	c.closeOnce.Do(func() { close(c.closeCh) })
	return nil
}

func (c *blockingChannel) CloseWrite() error                              { return nil }
func (c *blockingChannel) SendRequest(string, bool, []byte) (bool, error) { return false, nil }
func (c *blockingChannel) Stderr() io.ReadWriter                          { return nil }

type failingReadConn struct {
	err    error
	closed atomic.Bool
}

func (c *failingReadConn) Read([]byte) (int, error)    { return 0, c.err }
func (c *failingReadConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *failingReadConn) Close() error {
	c.closed.Store(true)
	return nil
}

func TestSSHChannelConnAbortDoesNotTouchSharedUnderlyingConn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	acceptedCh := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			acceptedCh <- conn
		}
	}()

	peerTCP, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer peerTCP.Close()
	sharedTCP := <-acceptedCh
	defer sharedTCP.Close()

	channel := newBlockingChannel()
	chanConn := newSSHChannelConn(channel, sharedTCP)

	// Must not expose the shared SSH transport connection via NetConn().
	_, exposesNetConn := any(chanConn).(interface{ NetConn() net.Conn })
	require.False(t, exposesNetConn)
	require.Equal(t, sharedTCP.LocalAddr(), chanConn.LocalAddr())
	require.Equal(t, sharedTCP.RemoteAddr(), chanConn.RemoteAddr())

	// Join with a failing workConn: aborting chanConn must close only the
	// channel and never call SetLinger(0) or Close on the shared SSH TCP socket.
	workConn := &failingReadConn{err: io.ErrUnexpectedEOF}
	_, _, errs := netpkg.Join(chanConn, workConn)
	require.NotEmpty(t, errs)
	require.True(t, channel.closed.Load())
	require.True(t, workConn.closed.Load())

	// Shared SSH TCP connection must remain open and cleanly deliver data + FIN.
	_, err = io.WriteString(sharedTCP, "other-channel-alive")
	require.NoError(t, err)
	require.NoError(t, sharedTCP.Close())

	require.NoError(t, peerTCP.SetReadDeadline(time.Now().Add(2*time.Second)))
	got, err := io.ReadAll(peerTCP)
	require.NoError(t, err, "shared SSH TCP socket must receive clean EOF, not RST from SetLinger(0)")
	require.Equal(t, "other-channel-alive", string(got))
}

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

package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	fmux "github.com/fatedier/yamux"
	quic "github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/server"
	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/pkg/util/version"
)

const preLoginTestAuth = "prelogin-gate-test-auth"

// TestMuxSessionIsClosedAfterThirdPreLoginStream checks the stream budget of a
// multiplexed connection: two streams may be accepted before the login, the
// third one closes the whole session.
func TestMuxSessionIsClosedAfterThirdPreLoginStream(t *testing.T) {
	svr := newPreLoginTestService(t)
	ln := startPreLoginTestListener(t, svr)
	session := openPreLoginTestSession(t, ln)

	for range 2 {
		stream, err := session.OpenStream()
		require.NoError(t, err)
		t.Cleanup(func() { _ = stream.Close() })
	}
	select {
	case <-session.CloseChan():
		t.Fatal("session was closed after two streams opened before login")
	case <-time.After(300 * time.Millisecond):
	}

	if _, err := session.OpenStream(); err != nil {
		t.Fatalf("open the third stream: %v", err)
	}
	select {
	case <-session.CloseChan():
	case <-time.After(5 * time.Second):
		t.Fatal("session was not closed after the third stream opened before login")
	}
}

// TestMuxSessionSurvivesConcurrentStreamsAfterLogin opens the streams a client
// with visitors needs at the moment it reads LoginResp, and checks that none of
// them is counted as a pre-login stream.
//
// The server side returns from its LoginResp write only after the delay of
// delayedWriteReturnConn, like a real socket whose bytes reach the peer while
// the sender is still in the write call. That gives the client room to open the
// streams while the login is being completed on the server, so a login mark
// placed after the LoginResp write is caught here instead of by timing luck.
func TestMuxSessionSurvivesConcurrentStreamsAfterLogin(t *testing.T) {
	svr := newPreLoginTestService(t)
	ln := startPreLoginTestListener(t, svr)
	session := openPreLoginTestSessionWithServerConn(t, ln, func(conn net.Conn) net.Conn {
		return &delayedWriteReturnConn{Conn: conn, delay: 300 * time.Millisecond}
	})

	stream, err := session.OpenStream()
	require.NoError(t, err)
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(10 * time.Second))
	writePreLoginTestLogin(t, stream, "prelogin-after-login")
	require.Empty(t, readPreLoginTestLoginResp(t, stream).Error)

	const probes = 20
	results := make(chan error, probes)
	for range probes {
		go func() {
			results <- probePreLoginTestStream(session)
		}()
	}
	for range probes {
		require.NoError(t, waitForResult(t, results, "post-login stream probe"))
	}
	require.False(t, session.IsClosed(), "session was closed after login")
}

// TestMuxSessionWithoutLoginIsClosed checks the login deadline, measured from
// the moment the session is created.
func TestMuxSessionWithoutLoginIsClosed(t *testing.T) {
	restorePreLoginTimeout(t, 300*time.Millisecond)

	svr := newPreLoginTestService(t)
	ln := startPreLoginTestListener(t, svr)
	session := openPreLoginTestSession(t, ln)

	// The first stream sends the first byte that lets the server finish its
	// TLS probe and create the mux session, but no Login follows.
	stream, err := session.OpenStream()
	require.NoError(t, err)
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(10 * time.Second))
	_, err = stream.Write(make([]byte, 9))
	require.NoError(t, err)

	select {
	case <-session.CloseChan():
	case <-time.After(5 * time.Second):
		t.Fatal("session was not closed after the login deadline")
	}
}

// TestSlowLoginWithinDeadlineSucceeds checks that a login plugin slower than a
// second does not count as a missing login while the deadline is not reached.
func TestSlowLoginWithinDeadlineSucceeds(t *testing.T) {
	restorePreLoginTimeout(t, 10*time.Second)

	svr := newPreLoginTestService(t)
	svr.pluginManager.Register(&slowLoginPlugin{delay: 1500 * time.Millisecond})
	ln := startPreLoginTestListener(t, svr)
	session := openPreLoginTestSession(t, ln)

	stream, err := session.OpenStream()
	require.NoError(t, err)
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(10 * time.Second))
	writePreLoginTestLogin(t, stream, "prelogin-slow-plugin")
	require.Empty(t, readPreLoginTestLoginResp(t, stream).Error)
	require.False(t, session.IsClosed(), "session was closed after a slow but successful login")
}

// TestNewWorkConnErrorReplyWriteTimeout checks that the error reply for an
// unknown run id is bounded by connWriteTimeout even when the peer never reads.
func TestNewWorkConnErrorReplyWriteTimeout(t *testing.T) {
	prev := connWriteTimeout
	connWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { connWriteTimeout = prev })

	svr := newPreLoginTestService(t)
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	handlerDone := make(chan struct{})
	go func() {
		svr.handleConnection(context.Background(), serverConn, false, nil, nil)
		close(handlerDone)
	}()

	require.NoError(t, msg.NewV1ReadWriter(clientConn).WriteMsg(&msg.NewWorkConn{RunID: "unknown-run-id"}))
	// The reply is never read, so only the write deadline can end the handler.
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handleConnection did not return while the error reply could not be written")
	}
}

// TestQUICConnectionIsClosedAfterThirdPreLoginStream covers the QUIC entry,
// which accepts streams per connection instead of per yamux session.
func TestQUICConnectionIsClosedAfterThirdPreLoginStream(t *testing.T) {
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{newPreLoginTestCertificate(t)},
		NextProtos:   []string{"frp"},
	}
	listener, err := quic.ListenAddr("127.0.0.1:0", tlsCfg, &quic.Config{})
	require.NoError(t, err)

	svr := &Service{}
	handlerDone := make(chan struct{})
	go func() {
		svr.HandleQUICListener(listener)
		close(handlerDone)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-handlerDone
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, listener.Addr().String(), &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"frp"},
	}, &quic.Config{})
	require.NoError(t, err)
	defer conn.CloseWithError(0, "")

	for range 3 {
		stream, err := conn.OpenStreamSync(ctx)
		require.NoError(t, err)
		// A QUIC stream is announced to the peer by its first frame, so write
		// one byte to make the server accept it.
		_, err = stream.Write([]byte{0xff})
		require.NoError(t, err)
	}

	select {
	case <-conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("quic connection was not closed after the third stream opened before login")
	}
}

func newPreLoginTestService(t *testing.T) *Service {
	t.Helper()
	cfg := &v1.ServerConfig{BindAddr: "127.0.0.1", ProxyBindAddr: "127.0.0.1"}
	require.NoError(t, cfg.Complete())
	cfg.BindPort = 0
	cfg.Auth.Method = v1.AuthMethodToken
	cfg.Auth.Token = preLoginTestAuth
	svr, err := NewService(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svr.Close() })
	return svr
}

func startPreLoginTestListener(t *testing.T, svr *Service) *connQueueListener {
	t.Helper()
	ln := &connQueueListener{conns: make(chan net.Conn, 4), done: make(chan struct{})}
	handlerDone := make(chan struct{})
	go func() {
		svr.HandleListener(ln, false)
		close(handlerDone)
	}()
	t.Cleanup(func() {
		close(ln.done)
		<-handlerDone
	})
	return ln
}

func openPreLoginTestSession(t *testing.T, ln *connQueueListener) *fmux.Session {
	t.Helper()
	return openPreLoginTestSessionWithServerConn(t, ln, nil)
}

func openPreLoginTestSessionWithServerConn(
	t *testing.T, ln *connQueueListener, wrapServerConn func(net.Conn) net.Conn,
) *fmux.Session {
	t.Helper()
	serverSide, clientSide := net.Pipe()
	if wrapServerConn != nil {
		serverSide = wrapServerConn(serverSide)
	}

	clientCfg := fmux.DefaultConfig()
	clientCfg.KeepAliveInterval = 30 * time.Second
	clientCfg.MaxStreamWindowSize = 6 * 1024 * 1024
	clientCfg.LogOutput = io.Discard
	session, err := fmux.Client(clientSide, clientCfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = session.Close()
		_ = serverSide.Close()
		_ = clientSide.Close()
	})

	select {
	case ln.conns <- serverSide:
	case <-time.After(3 * time.Second):
		t.Fatal("listener did not accept the test connection")
	}
	return session
}

func writePreLoginTestLogin(t *testing.T, stream net.Conn, clientID string) {
	t.Helper()
	login := &msg.Login{
		Version:   version.Full(),
		Hostname:  "prelogin-gate",
		Os:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		ClientID:  clientID,
		Timestamp: time.Now().Unix(),
	}
	login.PrivilegeKey = util.GetAuthKey(preLoginTestAuth, login.Timestamp)
	require.NoError(t, msg.NewV1ReadWriter(stream).WriteMsg(login))
}

func readPreLoginTestLoginResp(t *testing.T, stream net.Conn) *msg.LoginResp {
	t.Helper()
	var resp msg.LoginResp
	require.NoError(t, msg.NewV1ReadWriter(stream).ReadMsgInto(&resp))
	return &resp
}

// probePreLoginTestStream opens a stream, sends a first message the server
// rejects at once, and reports whether the server closed that stream instead of
// the whole session.
func probePreLoginTestStream(session *fmux.Session) error {
	stream, err := session.OpenStream()
	if err != nil {
		return err
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(10 * time.Second))
	// Eight bytes are consumed by the wire protocol magic check, the ninth is
	// an unknown message type.
	if _, err := stream.Write(make([]byte, 9)); err != nil {
		return err
	}
	_, err = stream.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("read after rejected first message: %w", err)
	}
	return nil
}

// delayedWriteReturnConn hands every write to the underlying connection at
// once, but the first write returns only after delay. Real sockets behave like
// this: the bytes are delivered before the peer's answer, long before the
// sender's write call returns.
type delayedWriteReturnConn struct {
	net.Conn
	delay time.Duration
	once  sync.Once
}

func (c *delayedWriteReturnConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.once.Do(func() { time.Sleep(c.delay) })
	return n, err
}

func restorePreLoginTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	prev := preLoginTimeout
	preLoginTimeout = timeout
	t.Cleanup(func() { preLoginTimeout = prev })
}

type slowLoginPlugin struct {
	delay time.Duration
}

func (*slowLoginPlugin) Name() string { return "slow-login" }

func (*slowLoginPlugin) IsSupport(op string) bool { return op == plugin.OpLogin }

func (p *slowLoginPlugin) Handle(context.Context, string, any) (*plugin.Response, any, error) {
	time.Sleep(p.delay)
	return &plugin.Response{Unchange: true}, nil, nil
}

func newPreLoginTestCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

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
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/auth"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/wire"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
)

type testConnector struct {
	conn   net.Conn
	closed atomic.Bool
}

func (c *testConnector) Open() error {
	return nil
}

func (c *testConnector) Connect() (net.Conn, error) {
	return c.conn, nil
}

func (c *testConnector) Close() error {
	c.closed.Store(true)
	return nil
}

type trackingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *trackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type handshakeDeadlineConn struct {
	net.Conn
	writeDeadlines []time.Time
	readDeadlines  []time.Time
	writeErr       error
}

func (c *handshakeDeadlineConn) SetWriteDeadline(d time.Time) error {
	c.writeDeadlines = append(c.writeDeadlines, d)
	return c.Conn.SetWriteDeadline(d)
}

func (c *handshakeDeadlineConn) SetReadDeadline(d time.Time) error {
	c.readDeadlines = append(c.readDeadlines, d)
	return c.Conn.SetReadDeadline(d)
}

func (c *handshakeDeadlineConn) SetDeadline(d time.Time) error {
	c.readDeadlines = append(c.readDeadlines, d)
	c.writeDeadlines = append(c.writeDeadlines, d)
	return c.Conn.SetDeadline(d)
}

func (c *handshakeDeadlineConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.writeErr = err
	return n, err
}

func TestHandshakeWriteDeadline(t *testing.T) {
	for _, path := range []string{"magic", "work", "login-v1", "login-v2"} {
		for _, tc := range []struct {
			name    string
			timeout int64
			block   bool
		}{
			{"blocked", 1, true},
			{"cleared", 1, false},
			{"zero", 0, false},
			{"negative", -1, false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					testHandshakeWriteDeadline(t, path, tc.timeout, tc.block)
				})
			})
		}
	}
}

func testHandshakeWriteDeadline(t *testing.T, path string, seconds int64, block bool) {
	raw, peer := net.Pipe()
	defer raw.Close()
	defer peer.Close()
	conn := &handshakeDeadlineConn{Conn: raw}
	connector := &testConnector{conn: conn}
	d := newTestControlSessionDialer(t, wire.ProtocolV1, connector, nil)
	d.common.Transport.DialServerTimeout = seconds
	timeout := time.Duration(seconds) * time.Second
	start := time.Now()
	done := make(chan error, 1)
	switch path {
	case "magic":
		go func() {
			_, err := newMessageConnector(connector, wire.ProtocolV2, timeout).Connect()
			done <- err
		}()
	case "work":
		ctl := &Control{
			xl: xlog.FromContextSafe(t.Context()),
			sessionCtx: &SessionContext{
				Common:    d.common,
				Auth:      d.auth,
				Connector: newMessageConnector(connector, wire.ProtocolV1, timeout),
			},
		}
		go func() {
			ctl.handleReqWorkConn(&msg.ReqWorkConn{})
			done <- conn.writeErr
		}()
	case "login-v1", "login-v2":
		if path == "login-v2" {
			d.common.Transport.WireProtocol = wire.ProtocolV2
		}
		go func() {
			_, err := d.exchangeLogin(conn, &msg.Login{})
			done <- err
		}()
	}

	var wantWrites []time.Time
	if timeout > 0 {
		wantWrites = []time.Time{start.Add(timeout), {}}
	}
	if block {
		time.Sleep(timeout)
		synctest.Wait()
		require.Len(t, done, 1)
		require.ErrorIs(t, <-done, os.ErrDeadlineExceeded)
		require.Equal(t, wantWrites, conn.writeDeadlines)
		require.Empty(t, conn.readDeadlines)
		return
	}

	if path == "magic" || path == "login-v2" {
		magic := make([]byte, len(wire.MagicV2))
		_, err := io.ReadFull(peer, magic)
		require.NoError(t, err)
		require.Equal(t, wire.MagicV2, string(magic))
	}
	switch path {
	case "work":
		require.NoError(t, msg.ReadMsgInto(peer, &msg.NewWorkConn{}))
	case "login-v1":
		require.NoError(t, msg.ReadMsgInto(peer, &msg.Login{}))
	case "login-v2":
		// Both remaining writes must share the deadline set before the magic.
		synctest.Wait()
		if timeout > 0 {
			require.Equal(t, wantWrites[:1], conn.writeDeadlines)
		}
		wc := wire.NewConn(peer)
		require.NoError(t, wc.ReadJSONFrame(wire.FrameTypeClientHello, &wire.ClientHello{}))
		synctest.Wait()
		if timeout > 0 {
			require.Equal(t, wantWrites[:1], conn.writeDeadlines)
		}
		require.NoError(t, msg.NewV2ReadWriterWithConn(wc).ReadMsgInto(&msg.Login{}))
	}

	// Inspect the deadline while the client is still waiting for the reply.
	synctest.Wait()
	require.Equal(t, wantWrites, conn.writeDeadlines)
	switch path {
	case "work":
		time.Sleep(time.Minute)
		require.NoError(t, msg.WriteMsg(peer, &msg.StartWorkConn{Error: "stop"}))
		require.NoError(t, <-done)
		require.Empty(t, conn.readDeadlines)
	case "login-v1", "login-v2":
		require.NoError(t, peer.Close())
		require.ErrorIs(t, <-done, io.EOF)
		require.Equal(t, []time.Time{start.Add(10 * time.Second), {}}, conn.readDeadlines)
	case "magic":
		require.NoError(t, <-done)
	}
}

func newTestControlSessionDialer(t *testing.T, protocol string, connector Connector, clientSpec *msg.ClientSpec) *controlSessionDialer {
	t.Helper()

	authRuntime, err := auth.BuildClientAuth(&v1.AuthClientConfig{
		Method: v1.AuthMethodToken,
		Token:  "token",
	})
	require.NoError(t, err)
	block, err := libcrypto.NewBlock(authRuntime.EncryptionKey())
	require.NoError(t, err)

	return &controlSessionDialer{
		ctx: context.Background(),
		common: &v1.ClientCommonConfig{
			User: "test-user",
			Transport: v1.ClientTransportConfig{
				Protocol:     "tcp",
				WireProtocol: protocol,
			},
		},
		auth:       authRuntime,
		encBlock:   block,
		clientSpec: clientSpec,
		connectorCreator: func(context.Context, *v1.ClientCommonConfig) Connector {
			return connector
		},
	}
}

func TestControlSessionDialerDialV1(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer serverRaw.Close()

	connector := &testConnector{conn: &trackingConn{Conn: clientRaw}}
	serverErrCh := make(chan error, 1)
	go func() {
		rw := msg.NewV1ReadWriter(serverRaw)
		var loginMsg msg.Login
		if err := rw.ReadMsgInto(&loginMsg); err != nil {
			serverErrCh <- err
			return
		}
		if loginMsg.RunID != "previous-run-id" {
			serverErrCh <- fmt.Errorf("unexpected previous run id: %s", loginMsg.RunID)
			return
		}
		if loginMsg.User != "test-user" {
			serverErrCh <- fmt.Errorf("unexpected user: %s", loginMsg.User)
			return
		}
		serverErrCh <- rw.WriteMsg(&msg.LoginResp{RunID: "run-v1"})
	}()

	dialer := newTestControlSessionDialer(t, wire.ProtocolV1, connector, nil)
	sessionCtx, err := dialer.Dial("previous-run-id")
	require.NoError(t, err)
	defer sessionCtx.Conn.Close()
	defer sessionCtx.Connector.Close()

	require.Equal(t, "run-v1", sessionCtx.RunID)
	require.Same(t, dialer.encBlock, sessionCtx.EncryptionBlock)
	require.Empty(t, sessionCtx.UDPPacketCodec)
	require.NotNil(t, sessionCtx.Conn)
	require.NotNil(t, sessionCtx.Connector)
	require.False(t, connector.closed.Load())
	require.NoError(t, <-serverErrCh)
}

func TestControlSessionDialerDialV2(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer serverRaw.Close()

	connector := &testConnector{conn: &trackingConn{Conn: clientRaw}}
	serverErrCh := make(chan error, 1)
	go func() {
		magic := make([]byte, len(wire.MagicV2))
		if _, err := io.ReadFull(serverRaw, magic); err != nil {
			serverErrCh <- err
			return
		}
		if string(magic) != wire.MagicV2 {
			serverErrCh <- fmt.Errorf("unexpected magic: %q", string(magic))
			return
		}

		wireConn := wire.NewConn(serverRaw)
		clientHelloFrame, err := wireConn.ReadFrame()
		if err != nil {
			serverErrCh <- err
			return
		}
		if clientHelloFrame.Type != wire.FrameTypeClientHello {
			serverErrCh <- fmt.Errorf("unexpected frame type %d, want %d", clientHelloFrame.Type, wire.FrameTypeClientHello)
			return
		}
		var hello wire.ClientHello
		if err := wireConn.UnmarshalFrame(clientHelloFrame, &hello); err != nil {
			serverErrCh <- err
			return
		}
		if err := wire.ValidateClientHello(hello); err != nil {
			serverErrCh <- err
			return
		}

		rw := msg.NewV2ReadWriterWithConn(wireConn)
		var loginMsg msg.Login
		if err := rw.ReadMsgInto(&loginMsg); err != nil {
			serverErrCh <- err
			return
		}
		if loginMsg.User != "test-user" {
			serverErrCh <- fmt.Errorf("unexpected user: %s", loginMsg.User)
			return
		}
		serverHello, err := wire.NewServerHello(hello)
		if err != nil {
			serverErrCh <- err
			return
		}
		serverHelloFrame, err := wire.NewJSONFrame(wire.FrameTypeServerHello, serverHello)
		if err != nil {
			serverErrCh <- err
			return
		}
		cryptoContext := wire.NewCryptoContext(
			serverHello.Selected.Crypto.Algorithm,
			clientHelloFrame.Payload,
			serverHelloFrame.Payload,
		)
		if err := wireConn.WriteFrame(serverHelloFrame); err != nil {
			serverErrCh <- err
			return
		}
		if err := rw.WriteMsg(&msg.LoginResp{RunID: "run-v2"}); err != nil {
			serverErrCh <- err
			return
		}

		controlRW, err := netpkg.NewAEADCryptoReadWriter(
			serverRaw,
			[]byte("token"),
			netpkg.AEADCryptoRoleServer,
			cryptoContext.Algorithm,
			cryptoContext.TranscriptHash,
		)
		if err != nil {
			serverErrCh <- err
			return
		}
		controlMsgRW := msg.NewReadWriter(controlRW, wire.ProtocolV2)
		var ping msg.Ping
		if err := controlMsgRW.ReadMsgInto(&ping); err != nil {
			serverErrCh <- err
			return
		}
		if ping.PrivilegeKey != "v2-ping" || ping.Timestamp != 12345 {
			serverErrCh <- fmt.Errorf("unexpected ping: %+v", ping)
			return
		}
		serverErrCh <- nil
	}()

	dialer := newTestControlSessionDialer(t, wire.ProtocolV2, connector, nil)
	sessionCtx, err := dialer.Dial("")
	require.NoError(t, err)
	defer sessionCtx.Conn.Close()
	defer sessionCtx.Connector.Close()

	require.Equal(t, "run-v2", sessionCtx.RunID)
	require.Equal(t, wire.UDPPacketCodecBinary, sessionCtx.UDPPacketCodec)
	require.NotNil(t, sessionCtx.Conn)
	require.NotNil(t, sessionCtx.Connector)
	require.False(t, connector.closed.Load())
	require.NoError(t, sessionCtx.Conn.WriteMsg(&msg.Ping{PrivilegeKey: "v2-ping", Timestamp: 12345}))
	require.NoError(t, <-serverErrCh)
}

func TestControlSessionDialerDialLoginErrorClosesResources(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer serverRaw.Close()

	clientConn := &trackingConn{Conn: clientRaw}
	connector := &testConnector{conn: clientConn}
	serverErrCh := make(chan error, 1)
	go func() {
		rw := msg.NewV1ReadWriter(serverRaw)
		var loginMsg msg.Login
		if err := rw.ReadMsgInto(&loginMsg); err != nil {
			serverErrCh <- err
			return
		}
		serverErrCh <- rw.WriteMsg(&msg.LoginResp{Error: "login denied"})
	}()

	dialer := newTestControlSessionDialer(t, wire.ProtocolV1, connector, nil)
	sessionCtx, err := dialer.Dial("")
	require.Nil(t, sessionCtx)
	require.ErrorContains(t, err, "login denied")
	require.True(t, clientConn.closed.Load())
	require.True(t, connector.closed.Load())
	require.NoError(t, <-serverErrCh)
}

func TestControlSessionDialerDialSSHTunnelSkipsControlEncryption(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer serverRaw.Close()

	connector := &testConnector{conn: &trackingConn{Conn: clientRaw}}
	serverErrCh := make(chan error, 1)
	go func() {
		rw := msg.NewV1ReadWriter(serverRaw)
		var loginMsg msg.Login
		if err := rw.ReadMsgInto(&loginMsg); err != nil {
			serverErrCh <- err
			return
		}
		if err := rw.WriteMsg(&msg.LoginResp{RunID: "run-ssh-tunnel"}); err != nil {
			serverErrCh <- err
			return
		}

		_ = serverRaw.SetReadDeadline(time.Now().Add(time.Second))
		var ping msg.Ping
		if err := rw.ReadMsgInto(&ping); err != nil {
			serverErrCh <- err
			return
		}
		serverErrCh <- nil
	}()

	dialer := newTestControlSessionDialer(t, wire.ProtocolV1, connector, &msg.ClientSpec{Type: "ssh-tunnel"})
	sessionCtx, err := dialer.Dial("")
	require.NoError(t, err)
	defer sessionCtx.Conn.Close()
	defer sessionCtx.Connector.Close()

	require.Equal(t, "run-ssh-tunnel", sessionCtx.RunID)
	require.NoError(t, sessionCtx.Conn.WriteMsg(&msg.Ping{}))
	require.NoError(t, <-serverErrCh)
}

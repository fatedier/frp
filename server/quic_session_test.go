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
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/config/v1/validation"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/transport"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/pkg/util/version"
)

func freeQUICUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	port := pc.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, pc.Close())
	return port
}

func newRunningQUICTestService(t *testing.T) (*Service, string, <-chan struct{}) {
	t.Helper()

	cfg := &v1.ServerConfig{
		BindAddr:      "127.0.0.1",
		ProxyBindAddr: "127.0.0.1",
		QUICBindPort:  freeQUICUDPPort(t),
	}
	require.NoError(t, cfg.Complete())
	cfg.BindPort = 0
	_, err := validation.NewConfigValidator(nil).ValidateServerConfig(cfg)
	require.NoError(t, err)

	svr, err := NewService(cfg)
	require.NoError(t, err)

	quicAddr := svr.quicListener.Addr().String()
	runDone := make(chan struct{})
	go func() {
		svr.Run(context.Background())
		close(runDone)
	}()
	t.Cleanup(func() {
		_ = svr.Close()
		<-runDone
	})
	return svr, quicAddr, runDone
}

func dialTestQUICConn(t *testing.T, addr string) *quic.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, addr, &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"frp"},
	}, &quic.Config{
		MaxIdleTimeout:  30 * time.Second,
		KeepAlivePeriod: 10 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
	})
	return conn
}

func loginTestQUICControl(t *testing.T, svr *Service, qconn *quic.Conn, runID string) *msg.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	stream, err := qconn.OpenStreamSync(ctx)
	require.NoError(t, err)
	streamConn := netpkg.QuicStreamToNetConn(stream, qconn)
	require.NoError(t, streamConn.SetDeadline(time.Now().Add(3*time.Second)))

	rawConn := msg.NewConn(streamConn, msg.NewV1ReadWriter(streamConn))
	now := time.Now().Unix()
	require.NoError(t, rawConn.WriteMsg(&msg.Login{
		Version:      version.Full(),
		RunID:        runID,
		ClientID:     "quic-test-client",
		Timestamp:    now,
		PrivilegeKey: util.GetAuthKey("", now),
	}))

	respMsg, err := rawConn.ReadMsg()
	require.NoError(t, err)
	loginResp, ok := respMsg.(*msg.LoginResp)
	require.True(t, ok, "expected *msg.LoginResp, got %T", respMsg)
	require.Empty(t, loginResp.Error)
	require.Equal(t, runID, loginResp.RunID)

	cryptoRW, err := netpkg.NewCryptoReadWriterWithBlock(streamConn, svr.encBlock)
	require.NoError(t, err)
	return msg.NewConn(streamConn, msg.NewV1ReadWriter(cryptoRW))
}

func assertQUICControlPingPong(t *testing.T, ctlConn *msg.Conn) {
	t.Helper()
	require.NoError(t, ctlConn.SetDeadline(time.Now().Add(3*time.Second)))
	now := time.Now().Unix()
	require.NoError(t, ctlConn.WriteMsg(&msg.Ping{
		Timestamp:    now,
		PrivilegeKey: util.GetAuthKey("", now),
	}))
	resp, err := ctlConn.ReadMsg()
	require.NoError(t, err)
	pong, ok := resp.(*msg.Pong)
	require.True(t, ok, "expected *msg.Pong, got %T", resp)
	require.Empty(t, pong.Error)
}

func countHandleQUICListenerGoroutines(t *testing.T) int {
	t.Helper()
	var profile bytes.Buffer
	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&profile, 2))
	count := 0
	for stack := range strings.SplitSeq(profile.String(), "\n\n") {
		if strings.Contains(stack, "github.com/fatedier/frp/server.(*Service).HandleQUICListener") {
			count++
		}
	}
	return count
}

func TestServiceCloseClosesQUICSessionsAndReleasesPort(t *testing.T) {
	svr, quicAddr, runDone := newRunningQUICTestService(t)

	// Keep both an authenticated QUIC session and an idle unauthenticated QUIC
	// session open without closing them from the client side.
	authedClient := dialTestQUICConn(t, quicAddr)
	authedCtlConn := loginTestQUICControl(t, svr, authedClient, "quic-shutdown-run")
	assertQUICControlPingPong(t, authedCtlConn)

	idleClient := dialTestQUICConn(t, quicAddr)

	// Wait until the server has accepted both sessions (1 listener + 2 session loops).
	require.Eventually(t, func() bool {
		return countHandleQUICListenerGoroutines(t) >= 3
	}, 3*time.Second, 10*time.Millisecond)

	require.NoError(t, svr.Close())
	waitForSignal(t, runDone, "service Run to exit after Close")

	waitForSignal(t, authedClient.Context().Done(), "authenticated QUIC client session to close on service shutdown")
	waitForSignal(t, idleClient.Context().Done(), "idle unauthenticated QUIC client session to close on service shutdown")

	require.Eventually(t, func() bool {
		return countHandleQUICListenerGoroutines(t) == 0
	}, 3*time.Second, 10*time.Millisecond, "HandleQUICListener and its session goroutines must exit")

	// Transport and UDP socket are explicitly closed by Service.Close(), so the
	// UDP port must be immediately rebindable.
	pc, err := net.ListenPacket("udp", quicAddr)
	require.NoError(t, err, "QUIC UDP port %s was not released after service Close", quicAddr)
	require.NoError(t, pc.Close())
}

func TestQUICControlReplacementClosesOldSession(t *testing.T) {
	svr, quicAddr, _ := newRunningQUICTestService(t)

	clientA := dialTestQUICConn(t, quicAddr)
	ctlConnA := loginTestQUICControl(t, svr, clientA, "quic-replace-run")
	assertQUICControlPingPong(t, ctlConnA)

	// Reconnect with the same RunID on a new QUIC connection; this must replace
	// the previous Control and close the old QUIC session.
	clientB := dialTestQUICConn(t, quicAddr)
	ctlConnB := loginTestQUICControl(t, svr, clientB, "quic-replace-run")

	waitForSignal(t, clientA.Context().Done(), "replaced QUIC client session to close")
	openCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := clientA.OpenStreamSync(openCtx)
	require.Error(t, err, "opening a stream on replaced QUIC session must fail")

	// A rejected non-control stream on the active session must only close that
	// stream and must not tear down the active QUIC connection.
	badStream, err := clientB.OpenStreamSync(openCtx)
	require.NoError(t, err)
	badConn := netpkg.QuicStreamToNetConn(badStream, clientB)
	require.NoError(t, badConn.SetDeadline(time.Now().Add(3*time.Second)))
	badMsgConn := msg.NewConn(badConn, msg.NewV1ReadWriter(badConn))
	require.NoError(t, badMsgConn.WriteMsg(&msg.NewWorkConn{RunID: "unknown-run-id"}))
	startMsg, err := badMsgConn.ReadMsg()
	require.NoError(t, err)
	startWork, ok := startMsg.(*msg.StartWorkConn)
	require.True(t, ok, "expected *msg.StartWorkConn, got %T", startMsg)
	require.NotEmpty(t, startWork.Error)

	// Replacement control session must remain healthy and serve Ping/Pong.
	assertQUICControlPingPong(t, ctlConnB)

	// Verify data forwarding works over a QUIC work stream on the replacement control.
	require.NoError(t, ctlConnB.SetDeadline(time.Now().Add(3*time.Second)))
	require.NoError(t, ctlConnB.WriteMsg(&msg.NewProxy{
		ProxyName: "quic-tcp",
		ProxyType: "tcp",
	}))
	proxyRespMsg, err := ctlConnB.ReadMsg()
	require.NoError(t, err)
	proxyResp, ok := proxyRespMsg.(*msg.NewProxyResp)
	require.True(t, ok, "expected *msg.NewProxyResp, got %T", proxyRespMsg)
	require.Empty(t, proxyResp.Error)
	require.NotEmpty(t, proxyResp.RemoteAddr)

	userConn, err := net.DialTimeout("tcp", proxyResp.RemoteAddr, 3*time.Second)
	require.NoError(t, err)
	defer userConn.Close()
	require.NoError(t, userConn.SetDeadline(time.Now().Add(3*time.Second)))

	reqWorkMsg, err := ctlConnB.ReadMsg()
	require.NoError(t, err)
	_, ok = reqWorkMsg.(*msg.ReqWorkConn)
	require.True(t, ok, "expected *msg.ReqWorkConn, got %T", reqWorkMsg)

	workStream, err := clientB.OpenStreamSync(openCtx)
	require.NoError(t, err)
	workNetConn := netpkg.QuicStreamToNetConn(workStream, clientB)
	defer workNetConn.Close()
	require.NoError(t, workNetConn.SetDeadline(time.Now().Add(3*time.Second)))
	workMsgConn := msg.NewConn(workNetConn, msg.NewV1ReadWriter(workNetConn))
	now := time.Now().Unix()
	require.NoError(t, workMsgConn.WriteMsg(&msg.NewWorkConn{
		RunID:        "quic-replace-run",
		Timestamp:    now,
		PrivilegeKey: util.GetAuthKey("", now),
	}))
	startWorkMsg, err := workMsgConn.ReadMsg()
	require.NoError(t, err)
	startWorkResp, ok := startWorkMsg.(*msg.StartWorkConn)
	require.True(t, ok, "expected *msg.StartWorkConn, got %T", startWorkMsg)
	require.Empty(t, startWorkResp.Error)
	require.Equal(t, "quic-tcp", startWorkResp.ProxyName)

	const payload = "hello-quic-data"
	_, err = workNetConn.Write([]byte(payload))
	require.NoError(t, err)
	got := make([]byte, len(payload))
	_, err = io.ReadFull(userConn, got)
	require.NoError(t, err)
	require.Equal(t, payload, string(got))

	// Repeated Close calls on quicSessionCloser must be idempotent.
	closer := quicSessionCloser{clientA}
	require.NoError(t, closer.Close())
	require.NoError(t, closer.Close())
}

func TestHandleQUICListenerWithoutRunContextFallback(t *testing.T) {
	tlsCfg, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	tlsCfg.NextProtos = []string{"frp"}

	ln, err := quic.ListenAddr("127.0.0.1:0", tlsCfg, &quic.Config{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	svr := &Service{}
	done := make(chan struct{})
	go func() {
		svr.HandleQUICListener(ln)
		close(done)
	}()

	require.NoError(t, ln.Close())
	waitForSignal(t, done, "HandleQUICListener without Run to exit on listener close")
}

func TestServiceCloseDrainsQueuedQUICConnections(t *testing.T) {
	cfg := &v1.ServerConfig{
		BindAddr:      "127.0.0.1",
		ProxyBindAddr: "127.0.0.1",
		QUICBindPort:  freeQUICUDPPort(t),
	}
	require.NoError(t, cfg.Complete())
	cfg.BindPort = 0
	_, err := validation.NewConfigValidator(nil).ValidateServerConfig(cfg)
	require.NoError(t, err)

	svr, err := NewService(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svr.Close() })

	quicAddr := svr.quicListener.Addr().String()

	// Complete handshakes before HandleQUICListener runs so connections stay
	// queued inside quic.Listener's accept queue with active keepalives.
	for range 8 {
		_ = dialTestQUICConn(t, quicAddr)
	}

	require.NoError(t, svr.Close())

	// Closing the explicit quic.Transport and UDPConn terminates queued
	// handshakes and releases the UDP port immediately despite client keepalives.
	pc, err := net.ListenPacket("udp", quicAddr)
	require.NoError(t, err, "QUIC UDP port %s was not released with queued connections", quicAddr)
	require.NoError(t, pc.Close())
}

func TestQUICDuplicateClientIDReceivesLoginRejection(t *testing.T) {
	svr, quicAddr, _ := newRunningQUICTestService(t)

	// Log in the first client with a fixed ClientID.
	clientA := dialTestQUICConn(t, quicAddr)
	ctlConnA := loginTestQUICControl(t, svr, clientA, "quic-dup-run-a")
	assertQUICControlPingPong(t, ctlConnA)

	// Log in a second client with the same ClientID ("quic-test-client") and a
	// different RunID; it must receive the LoginResp error instead of an abrupt
	// QUIC application error 0x0.
	clientB := dialTestQUICConn(t, quicAddr)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	stream, err := clientB.OpenStreamSync(ctx)
	require.NoError(t, err)
	streamConn := netpkg.QuicStreamToNetConn(stream, clientB)
	require.NoError(t, streamConn.SetDeadline(time.Now().Add(3*time.Second)))

	rawConn := msg.NewConn(streamConn, msg.NewV1ReadWriter(streamConn))
	now := time.Now().Unix()
	require.NoError(t, rawConn.WriteMsg(&msg.Login{
		Version:      version.Full(),
		RunID:        "quic-dup-run-b",
		ClientID:     "quic-test-client",
		Timestamp:    now,
		PrivilegeKey: util.GetAuthKey("", now),
	}))

	respMsg, err := rawConn.ReadMsg()
	require.NoError(t, err, "rejected QUIC login must still deliver LoginResp error")
	loginResp, ok := respMsg.(*msg.LoginResp)
	require.True(t, ok, "expected *msg.LoginResp, got %T", respMsg)
	require.Contains(t, loginResp.Error, "already online")

	// Existing healthy client must stay open.
	assertQUICControlPingPong(t, ctlConnA)
}

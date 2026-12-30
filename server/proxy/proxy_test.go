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

package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	goliblog "github.com/fatedier/golib/log"
	fmux "github.com/fatedier/yamux"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/server"
	"github.com/fatedier/frp/pkg/proto/wire"
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/xlog"
	"github.com/fatedier/frp/server/controller"
	"github.com/fatedier/frp/server/metrics"
)

type flakyProxyListener struct {
	net.Listener
	tempErr error
	fail    bool
}

func (l *flakyProxyListener) Accept() (net.Conn, error) {
	l.fail = !l.fail
	if l.fail {
		return nil, l.tempErr
	}
	return l.Listener.Accept()
}

func TestCommonTCPListenerResetsBackoffAfterSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		t.Cleanup(log.SetLogger(log.DebugLevel, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
		conn, peer := net.Pipe()
		defer peer.Close()
		ln := netpkg.NewInternalListener()
		require.NoError(t, ln.PutConn(conn))
		require.NoError(t, ln.Close())

		// Fail once before accepting the queued connection and once before reporting closure.
		temp := &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
		pxy := &BaseProxy{
			ctx:           xlog.NewContext(t.Context(), xlog.New().AppendPrefix("tcp")),
			listeners:     []net.Listener{&flakyProxyListener{Listener: ln, tempErr: temp}},
			configurer:    &v1.TCPProxyConfig{},
			rc:            &controller.ResourceController{PluginManager: plugin.NewManager()},
			getWorkConnFn: func() (*WorkConn, error) { return nil, net.ErrClosed },
		}
		pxy.startCommonTCPListenersHandler()
		defer pxy.cancelUserConns()
		// Advance the fake clock through both retries even if the delay fails to reset.
		time.Sleep(2 * time.Second)
		synctest.Wait()

		retryLog := "[I] [tcp] met temporary error: " + temp.Error() + ", sleep for 5ms ...\n"
		require.Equal(t, 2, strings.Count(logs.String(), retryLog), logs.String())
		require.Contains(t, logs.String(), "[D] [tcp] listener is closed:")
	})
}

func TestProxyWorkConnEncryptionBlock(t *testing.T) {
	cfg := &v1.TCPProxyConfig{}
	cfg.Transport.UseEncryption = true
	key := []byte("work-key")
	for _, name := range []string{"provided", "key-only"} {
		t.Run(name, func(t *testing.T) {
			opts := &Options{Configurer: cfg, EncryptionKey: bytes.Clone(key)}
			if name == "provided" {
				block, err := libcrypto.NewBlock(key)
				require.NoError(t, err)
				opts.EncryptionBlock = block
				opts.EncryptionKey = []byte("ignored")
			}
			proxy, err := NewProxy(t.Context(), opts)
			require.NoError(t, err)
			pxy := proxy.(*TCPProxy)
			require.NotNil(t, pxy.encryptionBlock)
			if opts.EncryptionBlock != nil {
				require.Same(t, opts.EncryptionBlock, pxy.encryptionBlock)
			}
			clear(opts.EncryptionKey)

			var buf bytes.Buffer
			raw := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&buf, &buf, nil), nil)
			conn, err := pxy.wrapWorkConn(raw)
			require.NoError(t, err)
			defer conn.Close()
			_, err = io.WriteString(conn, "work payload")
			require.NoError(t, err)
			got, err := libcrypto.Decode(buf.Bytes(), key)
			require.NoError(t, err)
			require.Equal(t, "work payload", string(got))
		})
	}
}

func TestWorkConnStartWritesStartWorkConn(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	serverMsgConn := msg.NewConn(server, msg.NewV2ReadWriter(server))
	clientMsgConn := msg.NewConn(client, msg.NewV2ReadWriter(client))
	workConn := NewWorkConn(serverMsgConn)

	in := &msg.StartWorkConn{ProxyName: "tcp", SrcAddr: "127.0.0.1", SrcPort: 1234}
	type startResult struct {
		conn net.Conn
		err  error
	}
	resultCh := make(chan startResult, 1)
	go func() {
		conn, err := workConn.Start(in)
		resultCh <- startResult{conn: conn, err: err}
	}()

	out, err := clientMsgConn.ReadMsg()
	require.NoError(t, err)
	require.Equal(t, in, out)

	result := <-resultCh
	require.NoError(t, result.err)
	require.Same(t, serverMsgConn, result.conn)
}

type countingAddr struct {
	net.Addr
	calls int
}

func (a *countingAddr) String() string {
	a.calls++
	return a.Addr.String()
}

func TestGetWorkConnFromPoolDebugAddress(t *testing.T) {
	for _, level := range []goliblog.Level{log.InfoLevel, log.DebugLevel} {
		t.Run(level.String(), func(t *testing.T) {
			var logs, payload bytes.Buffer
			t.Cleanup(log.SetLogger(level, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
			addr := &countingAddr{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}}
			conn := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&payload, &payload, nil), nil)
			conn.SetRemoteAddr(addr)
			rw := msg.NewV2ReadWriter(conn)
			pxy := &BaseProxy{
				name: "tcp",
				ctx:  xlog.NewContext(t.Context(), xlog.New().AppendPrefix("run")),
				getWorkConnFn: func() (*WorkConn, error) {
					return NewWorkConn(msg.NewConn(conn, rw)), nil
				},
			}
			workConn, err := pxy.GetWorkConnFromPool(nil, nil)
			require.NoError(t, err)
			defer workConn.Close()
			var start msg.StartWorkConn
			require.NoError(t, rw.ReadMsgInto(&start))
			require.Equal(t, msg.StartWorkConn{ProxyName: "tcp"}, start)
			if level == log.DebugLevel {
				require.Equal(t, 1, addr.calls)
				require.Contains(t, logs.String(), "[D] [run] get a new work connection: [127.0.0.1:1234]\n")
			} else {
				require.Zero(t, addr.calls)
				require.Zero(t, logs.Len())
			}
		})
	}
}

func TestGetWorkConnFromPoolStartWorkConnUnchangedForUDPWireV2(t *testing.T) {
	startMsg := getStartWorkConnFromPool(t, &v1.UDPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{Name: "udp", Type: string(v1.ProxyTypeUDP)},
	}, wire.ProtocolV2)

	require.Equal(t, msg.StartWorkConn{ProxyName: "udp"}, startMsg)
}

func TestGetWorkConnFromPoolLeavesRawTCPPayloadUnframed(t *testing.T) {
	startMsg := getStartWorkConnFromPool(t, &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{Name: "tcp", Type: string(v1.ProxyTypeTCP)},
	}, wire.ProtocolV2)

	require.Equal(t, msg.StartWorkConn{ProxyName: "tcp"}, startMsg)
}

func getStartWorkConnFromPool(t *testing.T, cfg v1.ProxyConfigurer, wireProtocol string) msg.StartWorkConn {
	t.Helper()

	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	serverMsgConn := msg.NewConn(server, msg.NewV2ReadWriter(server))
	clientMsgConn := msg.NewConn(client, msg.NewV2ReadWriter(client))
	pxy := &BaseProxy{
		name:         cfg.GetBaseConfig().Name,
		configurer:   cfg,
		poolCount:    0,
		ctx:          context.Background(),
		wireProtocol: wireProtocol,
		getWorkConnFn: func() (*WorkConn, error) {
			return NewWorkConn(serverMsgConn), nil
		},
	}

	errCh := make(chan error, 1)
	go func() {
		conn, err := pxy.GetWorkConnFromPool(nil, nil)
		if conn != nil {
			conn.Close()
		}
		errCh <- err
	}()

	var startMsg msg.StartWorkConn
	require.NoError(t, clientMsgConn.ReadMsgInto(&startMsg))
	require.NoError(t, <-errCh)
	return startMsg
}

type recordingServerMetrics struct {
	openCount  atomic.Int64
	closeCount atomic.Int64
	trafficIn  atomic.Int64
	trafficOut atomic.Int64
}

func (*recordingServerMetrics) NewClient()                              {}
func (*recordingServerMetrics) CloseClient()                            {}
func (*recordingServerMetrics) NewProxy(string, string, string, string) {}
func (*recordingServerMetrics) CloseProxy(string, string)               {}
func (m *recordingServerMetrics) OpenConnection(string, string)         { m.openCount.Add(1) }
func (m *recordingServerMetrics) CloseConnection(string, string)        { m.closeCount.Add(1) }
func (m *recordingServerMetrics) AddTrafficIn(_, _ string, n int64)     { m.trafficIn.Add(n) }
func (m *recordingServerMetrics) AddTrafficOut(_, _ string, n int64)    { m.trafficOut.Add(n) }

func TestProxyStatsConnTrafficDirectionAndCloseCount(t *testing.T) {
	origMetrics := metrics.Server
	t.Cleanup(func() { metrics.Server = origMetrics })

	t.Run("HTTPProxy GetRealConn", func(t *testing.T) {
		rec := &recordingServerMetrics{}
		metrics.Server = rec

		clientPipe, serverPipe := net.Pipe()
		t.Cleanup(func() {
			_ = clientPipe.Close()
			_ = serverPipe.Close()
		})

		serverMsgConn := msg.NewConn(serverPipe, msg.NewV2ReadWriter(serverPipe))
		clientMsgConn := msg.NewConn(clientPipe, msg.NewV2ReadWriter(clientPipe))

		cfg := &v1.HTTPProxyConfig{
			ProxyBaseConfig: v1.ProxyBaseConfig{Name: "web", Type: string(v1.ProxyTypeHTTP)},
		}
		pxy := &HTTPProxy{
			BaseProxy: &BaseProxy{
				name:         cfg.Name,
				configurer:   cfg,
				ctx:          xlog.NewContext(t.Context(), xlog.New()),
				xl:           xlog.New(),
				wireProtocol: wire.ProtocolV2,
				getWorkConnFn: func() (*WorkConn, error) {
					return NewWorkConn(serverMsgConn), nil
				},
			},
			cfg: cfg,
		}

		const reqBody = "http-request"
		const respBody = "http-response-body"
		peerDone := make(chan error, 1)
		go func() {
			var startMsg msg.StartWorkConn
			if err := clientMsgConn.ReadMsgInto(&startMsg); err != nil {
				peerDone <- err
				return
			}
			buf := make([]byte, len(reqBody))
			if _, err := io.ReadFull(clientPipe, buf); err != nil {
				peerDone <- err
				return
			}
			if _, err := clientPipe.Write([]byte(respBody)); err != nil {
				peerDone <- err
				return
			}
			peerDone <- nil
		}()

		conn, err := pxy.GetRealConn("127.0.0.1:8080")
		require.NoError(t, err)
		require.Equal(t, int64(1), rec.openCount.Load())

		_, err = conn.Write([]byte(reqBody))
		require.NoError(t, err)
		got := make([]byte, len(respBody))
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		require.Equal(t, respBody, string(got))
		require.NoError(t, <-peerDone)

		require.NoError(t, conn.Close())
		require.NoError(t, conn.Close())
		require.Equal(t, int64(1), rec.closeCount.Load())
		require.Equal(t, int64(len(reqBody)), rec.trafficIn.Load())
		require.Equal(t, int64(len(respBody)), rec.trafficOut.Load())
	})

	t.Run("BaseProxy handleUserTCPConnection", func(t *testing.T) {
		rec := &recordingServerMetrics{}
		metrics.Server = rec

		workClient, workServer := net.Pipe()
		userClient, userServer := net.Pipe()
		t.Cleanup(func() {
			_ = workClient.Close()
			_ = workServer.Close()
			_ = userClient.Close()
			_ = userServer.Close()
		})

		serverMsgConn := msg.NewConn(workServer, msg.NewV2ReadWriter(workServer))
		clientMsgConn := msg.NewConn(workClient, msg.NewV2ReadWriter(workClient))

		statsClock := netpkg.NewCoarseClock(5 * time.Millisecond)
		t.Cleanup(statsClock.Stop)

		cfg := &v1.TCPProxyConfig{
			ProxyBaseConfig: v1.ProxyBaseConfig{Name: "ssh", Type: string(v1.ProxyTypeTCP)},
		}
		pxy := &BaseProxy{
			name:       cfg.Name,
			configurer: cfg,
			rc: &controller.ResourceController{
				PluginManager: plugin.NewManager(),
				StatsClock:    statsClock,
			},
			ctx:          xlog.NewContext(t.Context(), xlog.New()),
			xl:           xlog.New(),
			wireProtocol: wire.ProtocolV2,
			getWorkConnFn: func() (*WorkConn, error) {
				return NewWorkConn(serverMsgConn), nil
			},
		}

		const fromUser = "user-bytes"
		const fromBackend = "backend-response-bytes"

		handleDone := make(chan struct{})
		go func() {
			defer close(handleDone)
			pxy.handleUserTCPConnection(t.Context(), userServer)
		}()

		workDone := make(chan error, 1)
		go func() {
			var startMsg msg.StartWorkConn
			if err := clientMsgConn.ReadMsgInto(&startMsg); err != nil {
				workDone <- err
				return
			}
			buf := make([]byte, len(fromUser))
			if _, err := io.ReadFull(workClient, buf); err != nil {
				workDone <- err
				return
			}
			if _, err := workClient.Write([]byte(fromBackend)); err != nil {
				workDone <- err
				return
			}
			_ = workClient.Close()
			workDone <- nil
		}()

		_, err := userClient.Write([]byte(fromUser))
		require.NoError(t, err)
		got := make([]byte, len(fromBackend))
		_, err = io.ReadFull(userClient, got)
		require.NoError(t, err)
		require.Equal(t, fromBackend, string(got))
		require.NoError(t, userClient.Close())

		require.NoError(t, <-workDone)
		<-handleDone

		require.Equal(t, int64(1), rec.openCount.Load())
		require.Equal(t, int64(1), rec.closeCount.Load())
		require.Equal(t, int64(len(fromUser)), rec.trafficIn.Load())
		require.Equal(t, int64(len(fromBackend)), rec.trafficOut.Load())
	})
}

func TestHandleUserTCPConnectionAbortsClientOnWorkConnReset(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	userServerCh := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			userServerCh <- conn
		}
	}()

	userClient, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer userClient.Close()
	userServer := <-userServerCh
	defer userServer.Close()

	// Use small TCP socket buffers so writes to userServer quickly backpressure
	// while unread bytes remain buffered in frps's yamux receive buffer.
	require.NoError(t, userClient.(*net.TCPConn).SetReadBuffer(16*1024))
	require.NoError(t, userServer.(*net.TCPConn).SetWriteBuffer(16*1024))

	// Use a short StreamCloseTimeout to deterministically trigger yamux's
	// half-close reset after a read pause while unread data is still buffered.
	muxLeft, muxRight := net.Pipe()
	clientCfg := netpkg.NewYamuxConfig(30*time.Second, io.Discard)
	clientCfg.EnableKeepAlive = false
	clientCfg.InitialStreamWindowSize = 1024 * 1024
	clientCfg.StreamCloseTimeout = 100 * time.Millisecond
	serverCfg := netpkg.NewYamuxConfig(30*time.Second, io.Discard)
	serverCfg.EnableKeepAlive = false
	serverCfg.InitialStreamWindowSize = 1024 * 1024

	clientMux, err := fmux.Client(muxLeft, clientCfg)
	require.NoError(t, err)
	defer clientMux.Close()
	serverMux, err := fmux.Server(muxRight, serverCfg)
	require.NoError(t, err)
	defer serverMux.Close()

	workClientStream, err := clientMux.OpenStream()
	require.NoError(t, err)
	workServerStream, err := serverMux.AcceptStream()
	require.NoError(t, err)

	serverMsgConn := msg.NewConn(workServerStream, msg.NewV2ReadWriter(workServerStream))
	clientMsgConn := msg.NewConn(workClientStream, msg.NewV2ReadWriter(workClientStream))

	cfg := &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{Name: "download", Type: string(v1.ProxyTypeTCP)},
	}
	pxy := &BaseProxy{
		name:       cfg.Name,
		configurer: cfg,
		rc: &controller.ResourceController{
			PluginManager: plugin.NewManager(),
		},
		ctx:          xlog.NewContext(t.Context(), xlog.New()),
		xl:           xlog.New(),
		wireProtocol: wire.ProtocolV2,
		getWorkConnFn: func() (*WorkConn, error) {
			return NewWorkConn(serverMsgConn), nil
		},
	}

	handleDone := make(chan struct{})
	go func() {
		defer close(handleDone)
		pxy.handleUserTCPConnection(t.Context(), userServer)
	}()

	var startMsg msg.StartWorkConn
	require.NoError(t, clientMsgConn.ReadMsgInto(&startMsg))

	// Send more data than fits in loopback TCP buffers, but within yamux's
	// initial stream window, then half-close as frpc does when the backend exits.
	payload := bytes.Repeat([]byte("a"), 1024*1024)
	n, err := workClientStream.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.NoError(t, workClientStream.Close())

	// Wait until clientMux's StreamCloseTimeout fires and resets the stream on serverMux.
	require.Eventually(t, func() bool {
		return serverMux.NumStreams() == 0
	}, 2*time.Second, 10*time.Millisecond)

	// Resume reading on the TCP client. Because the stream was reset before all
	// buffered bytes were delivered, the client must see a reset error rather
	// than a clean EOF on truncated data.
	require.NoError(t, userClient.SetReadDeadline(time.Now().Add(2*time.Second)))
	got, readErr := io.ReadAll(userClient)
	if len(got) < len(payload) {
		require.Error(t, readErr, "truncated download returned clean EOF after %d/%d bytes", len(got), len(payload))
	} else {
		t.Fatalf("test setup did not trigger backpressure: received all %d bytes", len(got))
	}
	<-handleDone
}

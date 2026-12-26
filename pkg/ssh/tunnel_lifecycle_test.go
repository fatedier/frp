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
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cryptossh "golang.org/x/crypto/ssh"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/version"
)

type mockPeerSession struct {
	conn       net.Conn
	login      *msg.Login
	proxyReady chan string
	closed     chan struct{}
}

func startMockSSHPeerServer(t *testing.T) (*netpkg.InternalListener, <-chan *mockPeerSession) {
	t.Helper()
	peerLn := netpkg.NewInternalListener()
	sessions := make(chan *mockPeerSession, 8)
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		openConns = make(map[net.Conn]struct{})
	)

	wg.Go(func() {
		for {
			conn, err := peerLn.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			openConns[conn] = struct{}{}
			mu.Unlock()

			wg.Go(func() {
				defer func() {
					mu.Lock()
					delete(openConns, conn)
					mu.Unlock()
					_ = conn.Close()
				}()

				rw := msg.NewV1ReadWriter(conn)
				raw, err := rw.ReadMsg()
				if err != nil {
					return
				}
				loginMsg, ok := raw.(*msg.Login)
				if !ok {
					return
				}
				runID := loginMsg.RunID
				if runID == "" {
					runID = "ssh-peer-run"
				}
				if err := rw.WriteMsg(&msg.LoginResp{
					Version: version.Full(),
					RunID:   runID,
				}); err != nil {
					return
				}
				sess := &mockPeerSession{
					conn:       conn,
					login:      loginMsg,
					proxyReady: make(chan string, 4),
					closed:     make(chan struct{}),
				}
				defer close(sess.closed)
				sessions <- sess

				for {
					m, err := rw.ReadMsg()
					if err != nil {
						return
					}
					if newProxy, ok := m.(*msg.NewProxy); ok {
						if err := rw.WriteMsg(&msg.NewProxyResp{
							ProxyName:  newProxy.ProxyName,
							RemoteAddr: "127.0.0.1:6000",
						}); err != nil {
							return
						}
						sess.proxyReady <- newProxy.ProxyName
					}
				}
			})
		}
	})

	t.Cleanup(func() {
		_ = peerLn.Close()
		mu.Lock()
		for conn := range openConns {
			_ = conn.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return peerLn, sessions
}

func startTestGateway(t *testing.T, peerLn *netpkg.InternalListener) (*Gateway, cryptossh.PublicKey, <-chan struct{}) {
	t.Helper()
	hostPath := filepath.Join(t.TempDir(), "host_key")
	g, err := NewGateway(v1.SSHTunnelGateway{
		AutoGenPrivateKeyPath: hostPath,
	}, "127.0.0.1", peerLn)
	require.NoError(t, err)

	hostBytes, err := os.ReadFile(hostPath)
	require.NoError(t, err)
	hostKey, err := cryptossh.ParsePrivateKey(hostBytes)
	require.NoError(t, err)

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		g.Run()
	}()
	t.Cleanup(func() {
		_ = g.Close()
		<-runDone
	})
	return g, hostKey.PublicKey(), runDone
}

func dialTestSSHTunnel(t *testing.T, addr string, hostKey cryptossh.PublicKey, proxyName string) (*cryptossh.Client, <-chan error) {
	t.Helper()
	client, err := cryptossh.Dial("tcp", addr, &cryptossh.ClientConfig{
		User:            "v0",
		HostKeyCallback: cryptossh.FixedHostKey(hostKey),
		Timeout:         3 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ok, _, err := client.SendRequest(RequestTypeForward, true, cryptossh.Marshal(&tcpipForward{
		Host: "127.0.0.1",
		Port: 8080,
	}))
	require.NoError(t, err)
	require.True(t, ok)

	ch, reqs, err := client.OpenChannel("session", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	go cryptossh.DiscardRequests(reqs)

	ok, err = ch.SendRequest("exec", true, cryptossh.Marshal(&execPayload{
		Command: "tcp --proxy-name " + proxyName,
	}))
	require.NoError(t, err)
	require.True(t, ok)

	// Wait for the gateway success banner confirming the virtual client proxy is running.
	bannerReady := make(chan struct{})
	bannerErrCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(ch)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "frp (via SSH)") {
				close(bannerReady)
				return
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			bannerErrCh <- scanErr
		} else {
			bannerErrCh <- net.ErrClosed
		}
	}()
	select {
	case <-bannerReady:
	case readErr := <-bannerErrCh:
		t.Fatalf("failed reading tunnel banner: %v", readErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSH tunnel ready banner")
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- client.Wait()
	}()
	return client, waitCh
}

func TestGatewayTunnelReconnectsAfterControlDisconnect(t *testing.T) {
	peerLn, sessions := startMockSSHPeerServer(t)
	g, hostKey, _ := startTestGateway(t, peerLn)

	sshClient, sshWaitCh := dialTestSSHTunnel(t, g.ln.Addr().String(), hostKey, "reconnect-proxy")

	var first *mockPeerSession
	select {
	case first = <-sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first peer session")
	}
	select {
	case name := <-first.proxyReady:
		require.Equal(t, "reconnect-proxy", name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial proxy registration")
	}

	// Drop the virtual client's control connection while keeping the SSH client connected.
	require.NoError(t, first.conn.Close())
	select {
	case <-first.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first peer session to close")
	}

	// The virtual client must reconnect over the still-open PeerListener and re-register its proxy.
	var second *mockPeerSession
	select {
	case second = <-sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for virtual client reconnect session")
	}
	require.Equal(t, "ssh-peer-run", second.login.RunID)
	select {
	case name := <-second.proxyReady:
		require.Equal(t, "reconnect-proxy", name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for re-registered proxy after reconnect")
	}

	// Cleanly shut down by closing the SSH client.
	require.NoError(t, sshClient.Close())
	select {
	case <-sshWaitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sshClient.Wait")
	}
	select {
	case <-second.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconnected peer session to close")
	}
}

func TestGatewayTunnelCleanExitOnSSHClientDisconnect(t *testing.T) {
	peerLn, sessions := startMockSSHPeerServer(t)
	g, hostKey, runDone := startTestGateway(t, peerLn)

	sshClient, sshWaitCh := dialTestSSHTunnel(t, g.ln.Addr().String(), hostKey, "client-disconnect-proxy")

	var sess *mockPeerSession
	select {
	case sess = <-sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer session")
	}
	select {
	case <-sess.proxyReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proxy registration")
	}

	// Client-initiated SSH disconnect must stop the virtual client cleanly.
	require.NoError(t, sshClient.Close())
	select {
	case <-sshWaitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sshClient.Wait")
	}
	select {
	case <-sess.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer session to close after SSH client disconnect")
	}

	require.NoError(t, g.Close())
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Gateway.Run to exit")
	}
}

func TestGatewayCloseTerminatesActiveTunnels(t *testing.T) {
	peerLn, sessions := startMockSSHPeerServer(t)
	g, hostKey, runDone := startTestGateway(t, peerLn)

	// Keep the SSH client open to verify Gateway.Close actively terminates the tunnel.
	_, sshWaitCh := dialTestSSHTunnel(t, g.ln.Addr().String(), hostKey, "gateway-close-proxy")

	var sess *mockPeerSession
	select {
	case sess = <-sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer session")
	}
	select {
	case <-sess.proxyReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proxy registration")
	}

	require.NoError(t, g.Close())

	select {
	case <-sshWaitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active SSH client to be closed by Gateway.Close")
	}
	select {
	case <-sess.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for virtual client peer session to close on Gateway.Close")
	}
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Gateway.Run and active tunnel goroutines to exit")
	}
}

func TestGatewayCloseAbortsStalledSSHSetup(t *testing.T) {
	peerLn := netpkg.NewInternalListener()
	defer peerLn.Close()

	g, hostKey, runDone := startTestGateway(t, peerLn)

	// Complete SSH handshake without sending tcpip-forward or exec so TunnelServer parks in setup wait.
	client, err := cryptossh.Dial("tcp", g.ln.Addr().String(), &cryptossh.ClientConfig{
		User:            "v0",
		HostKeyCallback: cryptossh.FixedHostKey(hostKey),
		Timeout:         3 * time.Second,
	})
	require.NoError(t, err)
	defer client.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- client.Wait()
	}()

	start := time.Now()
	require.NoError(t, g.Close())

	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled SSH client connection to close")
	}
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gateway.Run to exit on stalled SSH setup")
	}
	require.Less(t, time.Since(start), 2*time.Second, "Gateway.Close should not wait for the 3s setup timeout")
}

func TestGatewayCloseAfterMalformedForwardAndGlobalRequests(t *testing.T) {
	peerLn := netpkg.NewInternalListener()
	defer peerLn.Close()

	g, hostKey, runDone := startTestGateway(t, peerLn)

	client, err := cryptossh.Dial("tcp", g.ln.Addr().String(), &cryptossh.ClientConfig{
		User:            "v0",
		HostKeyCallback: cryptossh.FixedHostKey(hostKey),
		Timeout:         3 * time.Second,
	})
	require.NoError(t, err)
	defer client.Close()

	// Send a malformed tcpip-forward payload followed by many global requests so
	// exiting the request drain loop early would wedge the SSH mux on close.
	ok, _, err := client.SendRequest(RequestTypeForward, true, []byte{0})
	require.NoError(t, err)
	require.False(t, ok)

	for range 64 {
		_, _, reqErr := client.SendRequest("keepalive@test", false, nil)
		require.NoError(t, reqErr)
	}

	require.NoError(t, g.Close())

	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gateway.Run to exit after malformed forward and global requests")
	}
}

func TestGatewayCloseInterruptsStalledPeerLogin(t *testing.T) {
	peerLn := netpkg.NewInternalListener()
	peerAccepted := make(chan net.Conn, 1)
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		conn, err := peerLn.Accept()
		if err != nil {
			return
		}
		peerAccepted <- conn
		// Hold the peer connection open without answering LoginResp until the client closes it.
		buf := make([]byte, 1024)
		for {
			if _, err := conn.Read(buf); err != nil {
				_ = conn.Close()
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = peerLn.Close()
		<-peerDone
	})

	g, hostKey, runDone := startTestGateway(t, peerLn)

	client, err := cryptossh.Dial("tcp", g.ln.Addr().String(), &cryptossh.ClientConfig{
		User:            "v0",
		HostKeyCallback: cryptossh.FixedHostKey(hostKey),
		Timeout:         3 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ok, _, err := client.SendRequest(RequestTypeForward, true, cryptossh.Marshal(&tcpipForward{
		Host: "127.0.0.1",
		Port: 8080,
	}))
	require.NoError(t, err)
	require.True(t, ok)

	ch, reqs, err := client.OpenChannel("session", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	go cryptossh.DiscardRequests(reqs)

	ok, err = ch.SendRequest("exec", true, cryptossh.Marshal(&execPayload{
		Command: "tcp --proxy-name stalled-peer-proxy",
	}))
	require.NoError(t, err)
	require.True(t, ok)

	select {
	case <-peerAccepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for virtual client to reach stalled peer")
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- client.Wait()
	}()

	start := time.Now()
	require.NoError(t, g.Close())

	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSH client disconnect on Gateway.Close")
	}
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gateway.Run to exit with stalled peer login")
	}
	select {
	case <-peerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled peer connection to observe EOF")
	}
	require.Less(t, time.Since(start), 2*time.Second, "Gateway.Close should interrupt stalled pipe login without waiting 10s")
}

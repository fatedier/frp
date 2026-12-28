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

package tcpmux

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	httppkg "github.com/fatedier/frp/pkg/util/http"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/vhost"
)

func newHTTPConnectTestConn(r io.Reader, w io.Writer) net.Conn {
	return netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(r, w, nil), nil)
}

func TestHTTPConnectBufferedReplay(t *testing.T) {
	const request = "CONNECT secret.example.com:80 HTTP/1.1\r\n" +
		"Host: secret.example.com:80\r\nx-test:  raw\r\n\r\n"
	const trailing = "after-handshake"

	for _, tc := range []struct {
		name          string
		passthrough   bool
		payload       string
		wantRemainder bool
	}{
		{name: "pipelined", payload: "hello-pipelined"},
		{name: "spans buffer", payload: strings.Repeat("\x00\xffpayload", 1024), wantRemainder: true},
		{name: "passthrough", passthrough: true, payload: "hello-pipelined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// bytes.Buffer delivers the headers and payload bytes in the same Read.
			input := bytes.NewBufferString(request + tc.payload)
			conn := newHTTPConnectTestConn(input, io.Discard)
			muxer := &HTTPConnectTCPMuxer{passthrough: tc.passthrough}
			out, _, err := muxer.getHostFromHTTPConnect(conn)
			require.NoError(t, err)
			defer out.Close()
			require.Less(t, input.Len(), len(tc.payload), "expected payload bytes buffered with CONNECT")
			require.Equal(t, tc.wantRemainder, input.Len() > 0)

			input.WriteString(trailing)
			got, err := io.ReadAll(out)
			require.NoError(t, err)
			want := tc.payload + trailing
			if tc.passthrough {
				want = request + want
			}
			require.Equal(t, []byte(want), got)
		})
	}
}

func TestHTTPConnectAuth(t *testing.T) {
	muxer := &HTTPConnectTCPMuxer{}
	for _, tc := range []struct {
		name     string
		username string
		password string
		wantOK   bool
	}{
		{"wrong user", "carol", "right", false},
		{"wrong password", "alice", "wrong", false},
		{"both wrong", "carol", "wrong", false},
		{"both right", "alice", "right", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response bytes.Buffer
			conn := newHTTPConnectTestConn(http.NoBody, &response)
			defer conn.Close()
			ok, err := muxer.auth(conn, "alice", "right", map[string]string{
				"HTTPUser": tc.username,
				"HTTPPwd":  tc.password,
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				require.Zero(t, response.Len())
				return
			}

			resp, err := http.ReadResponse(bufio.NewReader(&response), nil)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusProxyAuthRequired, resp.StatusCode)
		})
	}
}

func newTestHTTPConnectMuxer(t *testing.T, passthrough bool) (string, net.Listener) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	muxer, err := NewHTTPConnectTCPMuxer(ln, passthrough, 2*time.Second)
	if err != nil {
		_ = ln.Close()
		require.NoError(t, err)
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		muxer.Run()
	}()
	t.Cleanup(func() {
		_ = muxer.Close()
		<-runDone
	})

	routeLn, err := muxer.Listen(context.Background(), &vhost.RouteConfig{
		Domain:   "secret.example.com",
		Username: "alice",
		Password: "correct-password",
	})
	require.NoError(t, err)

	return ln.Addr().String(), routeLn
}

func startRouteAccept(t *testing.T, routeLn net.Listener) <-chan net.Conn {
	t.Helper()

	accepted := make(chan net.Conn, 1)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		if c, err := routeLn.Accept(); err == nil {
			accepted <- c
		}
	}()

	t.Cleanup(func() {
		_ = routeLn.Close()
		<-acceptDone
		select {
		case c := <-accepted:
			_ = c.Close()
		default:
		}
	})

	return accepted
}

func assertOnly407Response(t *testing.T, addr, rawRequest string) {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

	_, err = io.WriteString(conn, rawRequest)
	require.NoError(t, err)

	raw, err := io.ReadAll(conn)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodConnect, "http://secret.example.com:80", nil)
	require.NoError(t, err)

	br := bufio.NewReader(bytes.NewReader(raw))
	resp, err := http.ReadResponse(br, req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusProxyAuthRequired, resp.StatusCode)
	require.Equal(t, `Basic realm="Restricted"`, resp.Header.Get("Proxy-Authenticate"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Empty(t, body)

	_, err = br.ReadByte()
	require.ErrorIs(t, err, io.EOF)
}

func TestHTTPConnectAuthResponses(t *testing.T) {
	failedCases := []struct {
		name        string
		passthrough bool
		authHeader  string
	}{
		{
			name:        "missing auth returns only 407 without 200 OK prefix",
			passthrough: false,
		},
		{
			name:        "wrong credentials return only 407 without 200 OK prefix",
			passthrough: false,
			authHeader:  httppkg.BasicAuth("alice", "wrong-password"),
		},
		{
			name:        "passthrough wrong credentials return only 407",
			passthrough: true,
			authHeader:  httppkg.BasicAuth("alice", "wrong-password"),
		},
	}

	for _, tc := range failedCases {
		t.Run(tc.name, func(t *testing.T) {
			addr, routeLn := newTestHTTPConnectMuxer(t, tc.passthrough)
			t.Cleanup(func() {
				_ = routeLn.Close()
			})

			rawReq := "CONNECT secret.example.com:80 HTTP/1.1\r\nHost: secret.example.com:80\r\n"
			if tc.authHeader != "" {
				rawReq += "Proxy-Authorization: " + tc.authHeader + "\r\n"
			}
			rawReq += "\r\n"

			assertOnly407Response(t, addr, rawReq)
		})
	}

	t.Run("valid auth returns 200 OK and tunnels traffic", func(t *testing.T) {
		addr, routeLn := newTestHTTPConnectMuxer(t, false)
		accepted := startRouteAccept(t, routeLn)

		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

		authHeader := httppkg.BasicAuth("alice", "correct-password")
		rawReq := "CONNECT secret.example.com:80 HTTP/1.1\r\n" +
			"Host: secret.example.com:80\r\n" +
			"Proxy-Authorization: " + authHeader + "\r\n\r\n"
		_, err = io.WriteString(conn, rawReq)
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodConnect, "http://secret.example.com:80", nil)
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), req)
		require.NoError(t, err)
		defer resp.Body.Close()

		require.Equal(t, http.StatusOK, resp.StatusCode)

		var backendConn net.Conn
		select {
		case backendConn = <-accepted:
			defer backendConn.Close()
		case <-time.After(2 * time.Second):
			t.Fatal("expected authenticated connection to be accepted")
		}
		require.NoError(t, backendConn.SetDeadline(time.Now().Add(2*time.Second)))

		_, err = io.WriteString(conn, "ping")
		require.NoError(t, err)

		buf := make([]byte, 4)
		_, err = io.ReadFull(backendConn, buf)
		require.NoError(t, err)
		require.Equal(t, "ping", string(buf))
	})

	t.Run("passthrough valid auth forwards CONNECT without muxer 200 OK", func(t *testing.T) {
		addr, routeLn := newTestHTTPConnectMuxer(t, true)
		accepted := startRouteAccept(t, routeLn)

		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

		authHeader := httppkg.BasicAuth("alice", "correct-password")
		rawReq := "CONNECT secret.example.com:80 HTTP/1.1\r\n" +
			"Host: secret.example.com:80\r\n" +
			"Proxy-Authorization: " + authHeader + "\r\n\r\n"
		_, err = io.WriteString(conn, rawReq)
		require.NoError(t, err)

		var backendConn net.Conn
		select {
		case backendConn = <-accepted:
			defer backendConn.Close()
		case <-time.After(2 * time.Second):
			t.Fatal("expected authenticated passthrough connection to be accepted")
		}
		require.NoError(t, backendConn.SetDeadline(time.Now().Add(2*time.Second)))

		forwardedReq, err := http.ReadRequest(bufio.NewReader(backendConn))
		require.NoError(t, err)
		defer forwardedReq.Body.Close()
		require.Equal(t, http.MethodConnect, forwardedReq.Method)
		require.Equal(t, "secret.example.com:80", forwardedReq.Host)
	})
}

type preloadedListener struct {
	conns    chan net.Conn
	accepted atomic.Int64
	closed   chan struct{}
	once     sync.Once
}

func newPreloadedListener(conns ...net.Conn) *preloadedListener {
	ch := make(chan net.Conn, len(conns))
	for _, c := range conns {
		ch <- c
	}
	return &preloadedListener{
		conns:  ch,
		closed: make(chan struct{}),
	}
}

func (l *preloadedListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		l.accepted.Add(1)
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *preloadedListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *preloadedListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}
}

func TestHTTPConnectTCPMuxerPreloadedListenerAndCustom404(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "404-a.html")
	pathB := filepath.Join(dir, "404-b.html")
	require.NoError(t, os.WriteFile(pathA, []byte("tcpmux-404-a"), 0o600))
	require.NoError(t, os.WriteFile(pathB, []byte("tcpmux-404-b"), 0o600))

	type instance struct {
		wantBody string
		ln       *preloadedListener
		muxer    *HTTPConnectTCPMuxer
		clients  []net.Conn
	}

	makeInstance := func(pagePath, wantBody string) *instance {
		const numConns = 6
		clients := make([]net.Conn, 0, numConns)
		servers := make([]net.Conn, 0, numConns)
		for range numConns {
			c, s := net.Pipe()
			t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
			clients = append(clients, c)
			servers = append(servers, s)
		}
		ln := newPreloadedListener(servers...)
		muxer, err := NewHTTPConnectTCPMuxer(ln, false, 2*time.Second, WithNotFoundPage(vhost.NewNotFoundPage(pagePath)))
		require.NoError(t, err)
		// Constructor must not accept connections before Run is called.
		require.Zero(t, ln.accepted.Load())
		return &instance{wantBody: wantBody, ln: ln, muxer: muxer, clients: clients}
	}

	insts := []*instance{
		makeInstance(pathA, "tcpmux-404-a"),
		makeInstance(pathB, "tcpmux-404-b"),
		makeInstance("", vhost.NotFound),
	}

	var runWG sync.WaitGroup
	for _, inst := range insts {
		runWG.Go(inst.muxer.Run)
	}
	t.Cleanup(func() {
		for _, inst := range insts {
			_ = inst.muxer.Close()
		}
		runWG.Wait()
	})

	var clientWG sync.WaitGroup
	for _, inst := range insts {
		for _, c := range inst.clients {
			clientWG.Go(func() {
				require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
				_, err := io.WriteString(c, "CONNECT unknown.example.com:80 HTTP/1.1\r\nHost: unknown.example.com:80\r\n\r\n")
				require.NoError(t, err)

				raw, err := io.ReadAll(c)
				require.NoError(t, err)

				req, err := http.NewRequest(http.MethodConnect, "http://unknown.example.com:80", nil)
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), req)
				require.NoError(t, err)
				defer resp.Body.Close()

				require.Equal(t, http.StatusNotFound, resp.StatusCode)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, inst.wantBody, string(body))
			})
		}
	}
	clientWG.Wait()
}

func TestHTTPConnectPreservesPipelinedPayload(t *testing.T) {
	addr, routeLn := newTestHTTPConnectMuxer(t, false)
	accepted := startRouteAccept(t, routeLn)

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))

	const pipelined = "hello-pipelined"
	const trailing = "after-handshake"

	authHeader := httppkg.BasicAuth("alice", "correct-password")
	rawReq := "CONNECT secret.example.com:80 HTTP/1.1\r\n" +
		"Host: secret.example.com:80\r\n" +
		"Proxy-Authorization: " + authHeader + "\r\n\r\n" +
		pipelined
	_, err = io.WriteString(conn, rawReq)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodConnect, "http://secret.example.com:80", nil)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var backendConn net.Conn
	select {
	case backendConn = <-accepted:
		defer backendConn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("expected authenticated connection to be accepted")
	}
	require.NoError(t, backendConn.SetDeadline(time.Now().Add(2*time.Second)))

	buf := make([]byte, len(pipelined))
	_, err = io.ReadFull(backendConn, buf)
	require.NoError(t, err)
	require.Equal(t, pipelined, string(buf))

	_, err = io.WriteString(conn, trailing)
	require.NoError(t, err)

	buf2 := make([]byte, len(trailing))
	_, err = io.ReadFull(backendConn, buf2)
	require.NoError(t, err)
	require.Equal(t, trailing, string(buf2))
}

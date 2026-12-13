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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	httppkg "github.com/fatedier/frp/pkg/util/http"
	"github.com/fatedier/frp/pkg/util/vhost"
)

func newTestHTTPConnectMuxer(t *testing.T, passthrough bool) (string, net.Listener) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	muxer, err := NewHTTPConnectTCPMuxer(ln, passthrough, 2*time.Second)
	if err != nil {
		_ = ln.Close()
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		_ = muxer.Close()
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

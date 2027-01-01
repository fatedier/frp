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

//go:build !frps

package client

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestHTTPProxyHandleFragmentedConnectMethod(t *testing.T) {
	require := require.New(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(err)
	defer ln.Close()

	const payload = "ping"
	echoErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			echoErr <- err
			return
		}
		defer conn.Close()

		buf := make([]byte, len(payload))
		if _, err = io.ReadFull(conn, buf); err != nil {
			echoErr <- err
			return
		}
		if string(buf) != payload {
			echoErr <- fmt.Errorf("unexpected payload %q", string(buf))
			return
		}
		_, err = conn.Write([]byte("echo:" + payload))
		echoErr <- err
	}()

	hp := &HTTPProxy{
		opts: &v1.HTTPProxyPluginOptions{},
		l:    NewProxyListener(),
	}

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	go hp.Handle(context.Background(), &ConnectionInfo{Conn: serverConn})

	require.NoError(clientConn.SetDeadline(time.Now().Add(5 * time.Second)))

	targetAddr := ln.Addr().String()
	req := "CONNECT " + targetAddr + " HTTP/1.1\r\nHost: " + targetAddr + "\r\n\r\n"
	_, err = clientConn.Write([]byte("CON"))
	require.NoError(err)
	_, err = clientConn.Write([]byte(req[len("CON"):]))
	require.NoError(err)

	rd := bufio.NewReader(clientConn)
	status, err := rd.ReadString('\n')
	require.NoError(err)
	require.Equal("HTTP/1.1 200 OK\r\n", status)
	line, err := rd.ReadString('\n')
	require.NoError(err)
	require.Equal("\r\n", line)

	_, err = clientConn.Write([]byte(payload))
	require.NoError(err)

	got := make([]byte, len("echo:"+payload))
	_, err = io.ReadFull(rd, got)
	require.NoError(err)
	require.Equal("echo:"+payload, string(got))

	select {
	case err := <-echoErr:
		require.NoError(err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for echo server")
	}
}

func newHTTPProxyConn(t *testing.T) net.Conn {
	t.Helper()

	hp, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hp.Close() })

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	go hp.Handle(context.Background(), &ConnectionInfo{Conn: serverConn})

	require.NoError(t, clientConn.SetDeadline(time.Now().Add(5*time.Second)))
	return clientConn
}

func TestHTTPProxyStreamsResponseOfUnknownLength(t *testing.T) {
	require := require.New(t)

	sendEvent := make(chan struct{})
	done := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(rw).Flush()
		select {
		case <-sendEvent:
		case <-done:
			return
		}
		_, _ = rw.Write([]byte("data: 1\n\n"))
		_ = http.NewResponseController(rw).Flush()
		<-done
	}))
	defer backend.Close()
	defer close(done)

	clientConn := newHTTPProxyConn(t)
	_, err := fmt.Fprintf(clientConn, "GET %s/ HTTP/1.1\r\nHost: %s\r\n\r\n", backend.URL, backend.Listener.Addr())
	require.NoError(err)

	// The backend keeps the response open, so the header and the event must
	// arrive before it ends.
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	require.NoError(err)
	defer func() {
		// Closing the body reads it to the end, so close the connection first.
		_ = clientConn.Close()
		_ = resp.Body.Close()
	}()
	require.Equal(http.StatusOK, resp.StatusCode)

	close(sendEvent)
	event := make([]byte, len("data: 1\n\n"))
	_, err = io.ReadFull(resp.Body, event)
	require.NoError(err)
	require.Equal("data: 1\n\n", string(event))
}

func TestHTTPProxyChunkedUploadAfterResponseHeaders(t *testing.T) {
	require := require.New(t)

	backend := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		rc := http.NewResponseController(rw)
		_ = rc.EnableFullDuplex()
		_ = rc.Flush()
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("reading upload: %v", err)
			return
		}
		_, _ = rw.Write(body)
	}))
	t.Cleanup(backend.Close)

	conn := newHTTPProxyConn(t)
	_, err := fmt.Fprintf(conn, "POST %s/ HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n",
		backend.URL, backend.Listener.Addr())
	require.NoError(err)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(err)
	defer resp.Body.Close()
	require.Equal(http.StatusOK, resp.StatusCode)

	_, err = io.WriteString(conn, "6\r\n world\r\n0\r\n\r\n")
	require.NoError(err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(err)
	require.Equal("hello world", string(body))
}

func TestHTTPProxyIgnoresEnvironmentProxy(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(rw, "backend")
	}))
	t.Cleanup(backend.Close)
	envProxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(envProxy.Close)
	envProxyURL, err := url.Parse(envProxy.URL)
	require.NoError(t, err)

	// The environment never applies to loopback addresses, so set the proxy on the
	// default transport instead.
	tr := http.DefaultTransport.(*http.Transport)
	original := tr.Proxy
	tr.Proxy = http.ProxyURL(envProxyURL)
	t.Cleanup(func() { tr.Proxy = original })

	conn := newHTTPProxyConn(t)
	_, err = fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: %s\r\n\r\n", backend.URL, backend.Listener.Addr())
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "backend", string(body))
	require.Nil(t, httpProxyTransport.Proxy)
}

type failingFlushWriter struct{ http.ResponseWriter }

func (failingFlushWriter) FlushError() error { return io.ErrClosedPipe }

func TestHTTPProxyInitialFlush(t *testing.T) {
	body := strings.Repeat("x", 64<<10)
	backend := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(rw).Flush()
		_, _ = io.WriteString(rw, body)
	}))
	defer backend.Close()

	hp := &HTTPProxy{}
	t.Run("without flusher", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := struct{ http.ResponseWriter }{rec}
		hp.HTTPHandler(rw, httptest.NewRequest(http.MethodGet, backend.URL, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, len(body), rec.Body.Len())
		require.Equal(t, body, rec.Body.String())
	})

	t.Run("flush error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		hp.HTTPHandler(failingFlushWriter{rec}, httptest.NewRequest(http.MethodGet, backend.URL, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Zero(t, rec.Body.Len())
	})
}

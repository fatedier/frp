package vhost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	httppkg "github.com/fatedier/frp/pkg/util/http"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

func TestHTTPConnectTunnel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		framing   string
		pipelined bool
	}{
		{name: "plain"},
		{name: "plain-early", pipelined: true},
		{name: "cl0", framing: "Content-Length: 0\r\n"},
		{name: "cl0-early", framing: "Content-Length: 0\r\n", pipelined: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, backend := net.Pipe()
			defer remote.Close()
			defer backend.Close()
			require.NoError(t, backend.SetDeadline(time.Now().Add(5*time.Second)))

			rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
			require.NoError(t, rp.Register(RouteConfig{
				Domain:   "target.example.com",
				Username: "alice",
				Password: "secret",
				CreateConnFn: func(string) (net.Conn, error) {
					return remote, nil
				},
			}))
			listener := netpkg.NewInternalListener()
			server := &http.Server{Handler: rp, ReadHeaderTimeout: time.Second}
			serveErr := make(chan error, 1)
			go func() {
				serveErr <- server.Serve(listener)
			}()
			defer func() {
				require.NoError(t, server.Close())
				require.ErrorIs(t, <-serveErr, http.ErrServerClosed)
			}()

			client, incoming := net.Pipe()
			defer client.Close()
			defer incoming.Close()
			require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
			require.NoError(t, listener.PutConn(incoming))

			proxyAuth := httppkg.BasicAuth("alice", "secret")
			request := "CONNECT target.example.com:443 HTTP/1.1\r\nHost: target.example.com:443\r\n" +
				"X-Connect-Test: tunnel\r\nProxy-Authorization: " + proxyAuth + "\r\n" + tc.framing + "\r\n"
			if tc.pipelined {
				// One pipe write puts the tunnel data in net/http's request buffer.
				request += "early data"
			}
			_, err := io.WriteString(client, request)
			require.NoError(t, err)
			backendReader := bufio.NewReader(backend)
			req, err := http.ReadRequest(backendReader)
			require.NoError(t, err)
			defer req.Body.Close()
			require.Equal(t, http.MethodConnect, req.Method)
			require.Equal(t, "target.example.com:443", req.Host)
			require.Equal(t, "target.example.com:443", req.URL.Host)
			require.Equal(t, "tunnel", req.Header.Get("X-Connect-Test"))
			require.Equal(t, proxyAuth, req.Header.Get("Proxy-Authorization"))
			require.Zero(t, req.ContentLength)
			require.Empty(t, req.TransferEncoding)
			if tc.pipelined {
				data := make([]byte, len("early data"))
				_, err = io.ReadFull(backendReader, data)
				require.NoError(t, err)
				require.Equal(t, "early data", string(data))
			}

			writeErr := make(chan error, 1)
			go func() {
				_, err := io.WriteString(backend, "HTTP/1.1 200 Connection Established\r\n\r\nreply")
				writeErr <- err
			}()
			clientReader := bufio.NewReader(client)
			response, err := http.ReadResponse(clientReader, req)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, http.StatusOK, response.StatusCode)
			reply := make([]byte, len("reply"))
			_, err = io.ReadFull(clientReader, reply)
			require.NoError(t, err)
			require.Equal(t, "reply", string(reply))
			require.NoError(t, <-writeErr)

			_, err = io.WriteString(client, "later data")
			require.NoError(t, err)
			data := make([]byte, len("later data"))
			_, err = io.ReadFull(backendReader, data)
			require.NoError(t, err)
			require.Equal(t, "later data", string(data))
		})
	}
}

func TestHTTPConnectRejectsContent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		framing string
		body    string
	}{
		{name: "content-length", framing: "Content-Length: 1\r\n", body: "X"},
		{name: "chunked", framing: "Transfer-Encoding: chunked\r\n", body: "1\r\nX\r\n0\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backendCalls := 0
			rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
			require.NoError(t, rp.Register(RouteConfig{
				Domain: "target.example.com",
				CreateConnFn: func(string) (net.Conn, error) {
					backendCalls++
					return nil, io.ErrClosedPipe
				},
			}))
			req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
				"CONNECT target.example.com:443 HTTP/1.1\r\nHost: target.example.com:443\r\n" + tc.framing + "\r\n" + tc.body)))
			require.NoError(t, err)
			defer req.Body.Close()
			rw := &connectTestResponseWriter{ResponseRecorder: httptest.NewRecorder()}

			rp.ServeHTTP(rw, req)

			require.Equal(t, http.StatusBadRequest, rw.Code)
			require.Zero(t, rw.hijackCalls, "reject content before Hijack")
			require.Zero(t, backendCalls, "reject content before creating a backend")
		})
	}
}

func TestHTTPConnectHeaderWriteFailure(t *testing.T) {
	for _, originalBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("originalBody=%v", originalBody), func(t *testing.T) {
			client, incoming := net.Pipe()
			defer client.Close()
			defer incoming.Close()
			remote, backend := net.Pipe()
			defer remote.Close()
			defer backend.Close()
			clientConn := &connectTestConn{Conn: incoming}
			remoteConn := &connectTestConn{Conn: remote, failWrites: true}
			rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
			require.NoError(t, rp.Register(RouteConfig{
				Domain: "target.example.com",
				CreateConnFn: func(string) (net.Conn, error) {
					return remoteConn, nil
				},
			}))
			req := httptest.NewRequest(http.MethodConnect, "target.example.com:443", nil)
			require.Equal(t, "target.example.com:443", req.Host)
			originalURL := *req.URL
			body := &connectTestBody{}
			if originalBody {
				req.Body = body
			}
			requestBody := req.Body
			getBodyCalls := 0
			req.GetBody = func() (io.ReadCloser, error) {
				getBodyCalls++
				return body, nil
			}
			req.Header.Set("Content-Length", "0")
			req.Header.Set("Trailer", "X-Connect-Trailer")
			req.Trailer = http.Header{"X-Connect-Trailer": {"value"}}
			originalHeader, originalTrailer := req.Header.Clone(), req.Trailer.Clone()
			rw := &connectTestResponseWriter{
				ResponseRecorder: httptest.NewRecorder(),
				conn:             clientConn,
				buffered:         bufio.NewReadWriter(bufio.NewReader(clientConn), bufio.NewWriter(clientConn)),
			}

			rp.ServeHTTP(rw, req)

			require.Equal(t, 1, rw.hijackCalls)
			require.Zero(t, body.reads, "do not read the original Body after Hijack")
			require.Zero(t, body.closes, "do not close the original Body after Hijack")
			require.Positive(t, remoteConn.writes.Load(), "exercise CONNECT header write failure")
			require.True(t, remoteConn.closed.Load(), "close backend on CONNECT header write failure")
			require.True(t, clientConn.closed.Load(), "close client on CONNECT header write failure")
			require.Zero(t, remoteConn.reads.Load(), "do not start Join after header write failure")
			require.Zero(t, clientConn.reads.Load(), "do not start Join after header write failure")
			require.Zero(t, getBodyCalls)
			require.Equal(t, requestBody, req.Body)
			require.NotNil(t, req.GetBody)
			require.Equal(t, originalURL, *req.URL)
			require.Equal(t, originalHeader, req.Header)
			require.Equal(t, originalTrailer, req.Trailer)
		})
	}
}

type connectTestResponseWriter struct {
	*httptest.ResponseRecorder
	conn        net.Conn
	buffered    *bufio.ReadWriter
	hijackCalls int
}

func (rw *connectTestResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	rw.hijackCalls++
	if rw.conn == nil {
		return nil, nil, io.ErrClosedPipe
	}
	return rw.conn, rw.buffered, nil
}

type connectTestConn struct {
	net.Conn
	failWrites bool
	closed     atomic.Bool
	reads      atomic.Int32
	writes     atomic.Int32
}

func (c *connectTestConn) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.Conn.Read(p)
}

func (c *connectTestConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	if c.failWrites {
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func (c *connectTestConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type connectTestBody struct {
	reads  int
	closes int
}

func (b *connectTestBody) Read([]byte) (int, error) {
	b.reads++
	return 0, io.ErrUnexpectedEOF
}

func (b *connectTestBody) Close() error {
	b.closes++
	return nil
}

func TestHTTPReverseProxyRequestAndIdleConnection(t *testing.T) {
	(*HTTPReverseProxy)(nil).Close()
	(&HTTPReverseProxy{}).Close()
	rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
	defer rp.Close()
	require.Equal(t, 512, rp.transport.MaxIdleConns)
	require.Equal(t, 64, rp.transport.MaxIdleConnsPerHost)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = fmt.Fprintf(w, "%s %s %s", req.Host, req.RequestURI, req.Header.Get("X-Test"))
	}))
	defer backend.Close()
	conn, err := net.Dial("tcp", backend.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	remote := &connectTestConn{Conn: conn}
	require.NoError(t, rp.Register(RouteConfig{
		Domain:       "app.example.com",
		Username:     "alice",
		Password:     "secret",
		RewriteHost:  "backend.example.com",
		Headers:      map[string]string{"X-Test": "outbound"},
		CreateConnFn: func(string) (net.Conn, error) { return remote, nil },
	}))
	req := httptest.NewRequest(http.MethodGet, "/items?id=1", nil)
	req.Host = "app.example.com:80"
	req.SetBasicAuth("alice", "secret")
	in := rp.injectRequestInfoToCtx(req)
	require.NotSame(t, req, in)
	require.Same(t, req.URL, in.URL)
	in.Header.Set("X-Test", "inbound")
	require.Equal(t, "inbound", req.Header.Get("X-Test"))
	require.Nil(t, req.Context().Value(RouteInfoKey))
	originalHeader, originalURL := req.Header.Clone(), *req.URL

	rw := httptest.NewRecorder()
	rp.ServeHTTP(rw, req)
	require.Equal(t, http.StatusOK, rw.Code)
	require.Equal(t, "backend.example.com /items?id=1 outbound", rw.Body.String())
	require.Equal(t, originalHeader, req.Header)
	require.Equal(t, originalURL, *req.URL)
	require.Equal(t, "app.example.com:80", req.Host)
	require.False(t, remote.closed.Load())
	rp.Close()
	require.True(t, remote.closed.Load())
}

func TestHTTPReverseProxyPoolKey(t *testing.T) {
	for _, tc := range []struct {
		name, domain, location, user, endpoint string
	}{
		{"empty", "", "", "", ""},
		{"direct", "App.Example.com.", "/api", "alice", ""},
		{"endpoint", "*.example.com", "/api/v1", "user.name", "backend/1"},
	} {
		for _, registered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/registered=%t", tc.name, registered), func(t *testing.T) {
				rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
				rc := RouteConfig{Domain: tc.domain, Location: tc.location, RouteByHTTPUser: tc.user}
				if tc.endpoint != "" {
					rc.ChooseEndpointFn = func() (string, error) { return tc.endpoint, nil }
				}
				if registered {
					require.NoError(t, rp.Register(rc))
				} else {
					require.NoError(t, rp.vhostRouter.Add(tc.domain, tc.location, tc.user, &rc))
				}
				req := httptest.NewRequest(http.MethodGet, tc.location+"/items", nil)
				req.Host = strings.Replace(tc.domain, "*", "app", 1)
				req.SetBasicAuth(tc.user, "secret")
				in := rp.injectRequestInfoToCtx(req)
				route := in.Context().Value(RouteConfigKey).(*RouteConfig)
				require.NotNil(t, route)
				prefix := tc.domain + "." + base64.StdEncoding.EncodeToString([]byte(tc.location)) +
					"." + base64.StdEncoding.EncodeToString([]byte(tc.user)) + "."
				if registered {
					require.Equal(t, prefix, route.poolKeyPrefix)
				}
				out := in.Clone(in.Context())
				rp.proxy.(*httputil.ReverseProxy).Rewrite(&httputil.ProxyRequest{In: in, Out: out})
				require.Equal(t, prefix+base64.StdEncoding.EncodeToString([]byte(tc.endpoint)), out.URL.Host)
				require.Equal(t, tc.endpoint, out.Context().Value(RouteInfoKey).(*RequestRouteInfo).Endpoint)
				require.Empty(t, rc.poolKeyPrefix)
			})
		}
	}
}

func TestHTTPReverseProxyDialContext(t *testing.T) {
	info := &RequestRouteInfo{
		Host: "APP.example.com.:80", URL: "/api", HTTPUser: "alice", Endpoint: "backend", RemoteAddr: "127.0.0.1:1234",
	}
	ctx := context.WithValue(t.Context(), RouteInfoKey, info)
	rc := RouteConfig{
		Domain: "app.example.com",
		CreateConnByEndpointFn: func(endpoint, addr string) (net.Conn, error) {
			require.Equal(t, info.Endpoint, endpoint)
			require.Equal(t, info.RemoteAddr, addr)
			return nil, io.ErrClosedPipe
		},
		CreateConnFn: func(addr string) (net.Conn, error) {
			require.Equal(t, info.RemoteAddr, addr)
			return nil, io.EOF
		},
	}

	// Any router lookup would panic with a nil router.
	rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, nil)
	dial := rp.transport.DialContext
	_, err := dial(context.WithValue(ctx, RouteConfigKey, &rc), "tcp", "")
	require.ErrorIs(t, err, io.ErrClosedPipe)
	direct := &RouteConfig{CreateConnFn: rc.CreateConnFn}
	_, err = dial(context.WithValue(ctx, RouteConfigKey, direct), "tcp", "")
	require.ErrorIs(t, err, io.EOF)
	_, err = dial(context.WithValue(ctx, RouteConfigKey, &RouteConfig{}), "tcp", "")
	require.EqualError(t, err, "no route found: app.example.com /api alice")

	rp = NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
	require.NoError(t, rp.Register(rc))
	for _, fallback := range []context.Context{ctx, context.WithValue(ctx, RouteConfigKey, (*RouteConfig)(nil))} {
		_, err = rp.transport.DialContext(fallback, "tcp", "")
		require.ErrorIs(t, err, io.ErrClosedPipe)
	}
	_, err = rp.CreateConnection(info, false)
	require.ErrorIs(t, err, io.EOF)
	rp.UnRegister(rc)
	_, err = rp.CreateConnection(info, true)
	require.EqualError(t, err, "no route found: app.example.com /api alice")
}

func TestHTTPServerProtocols(t *testing.T) {
	rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Handler:           rp,
		ReadHeaderTimeout: time.Second,
		Protocols:         protocols,
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	defer func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-serveErr, http.ErrServerClosed)
	}()

	require.True(t, server.Protocols.HTTP1())
	require.True(t, server.Protocols.UnencryptedHTTP2())

	t.Run("HTTP/1.1", func(t *testing.T) {
		transport := &http.Transport{Protocols: httpProtocols(true, false)}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport}
		response, err := client.Get("http://" + listener.Addr().String() + "/")
		require.NoError(t, err)
		defer response.Body.Close()

		require.Equal(t, "HTTP/1.1", response.Proto)
		require.Equal(t, http.StatusNotFound, response.StatusCode)
	})

	t.Run("HTTP/2 prior knowledge", func(t *testing.T) {
		transport := &http.Transport{Protocols: httpProtocols(false, true)}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport}
		response, err := client.Get("http://" + listener.Addr().String() + "/")
		require.NoError(t, err)
		defer response.Body.Close()

		require.Equal(t, "HTTP/2.0", response.Proto)
		require.Equal(t, http.StatusNotFound, response.StatusCode)
	})

	t.Run("HTTP/1.1 Upgrade h2c", func(t *testing.T) {
		conn, err := net.Dial("tcp", listener.Addr().String())
		require.NoError(t, err)
		defer conn.Close()

		_, err = fmt.Fprintf(conn,
			"GET / HTTP/1.1\r\nHost: %s\r\n"+
				"Connection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\n"+
				"HTTP2-Settings: AAMAAABkAAQCAAAAAAIAAAAA\r\n\r\n",
			listener.Addr())
		require.NoError(t, err)
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		defer response.Body.Close()

		require.NotEqual(t, http.StatusSwitchingProtocols, response.StatusCode)
	})
}

func httpProtocols(http1, unencryptedHTTP2 bool) *http.Protocols {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(http1)
	protocols.SetUnencryptedHTTP2(unencryptedHTTP2)
	return protocols
}

func TestCheckRouteAuthByRequest(t *testing.T) {
	rc := &RouteConfig{
		Username: "alice",
		Password: "secret",
	}

	t.Run("rejects nil route config", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		require.False(t, checkRouteAuthByRequest(req, nil))
	})

	t.Run("accepts route without credentials", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		require.True(t, checkRouteAuthByRequest(req, &RouteConfig{}))
	})

	t.Run("accepts authorization header", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.SetBasicAuth("alice", "secret")
		require.True(t, checkRouteAuthByRequest(req, rc))
	})

	t.Run("accepts proxy authorization header", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://target.example.com/", nil)
		req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("alice", "secret"))
		require.True(t, checkRouteAuthByRequest(req, rc))
	})

	t.Run("rejects authorization fallback for proxy request", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://target.example.com/", nil)
		req.SetBasicAuth("alice", "secret")
		require.False(t, checkRouteAuthByRequest(req, rc))
	})

	t.Run("rejects wrong proxy authorization even when authorization matches", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://target.example.com/", nil)
		req.SetBasicAuth("alice", "secret")
		req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("alice", "wrong"))
		require.False(t, checkRouteAuthByRequest(req, rc))
	})

	t.Run("rejects when neither header matches", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://target.example.com/", nil)
		req.SetBasicAuth("alice", "wrong")
		req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("alice", "wrong"))
		require.False(t, checkRouteAuthByRequest(req, rc))
	})

	t.Run("rejects proxy authorization on direct request", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("alice", "secret"))
		require.False(t, checkRouteAuthByRequest(req, rc))
	})
}

func TestGetRequestRouteUser(t *testing.T) {
	t.Run("proxy request uses proxy authorization username", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://target.example.com/", nil)
		req.Host = "target.example.com"
		req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("proxy-user", "proxy-pass"))
		req.SetBasicAuth("direct-user", "direct-pass")

		require.Equal(t, "proxy-user", getRequestRouteUser(req))
	})

	t.Run("connect request keeps proxy authorization routing", func(t *testing.T) {
		req := httptest.NewRequest("CONNECT", "http://target.example.com:443", nil)
		req.Host = "target.example.com:443"
		req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("proxy-user", "proxy-pass"))
		req.SetBasicAuth("direct-user", "direct-pass")

		require.Equal(t, "proxy-user", getRequestRouteUser(req))
	})

	t.Run("direct request uses authorization username", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "example.com"
		req.SetBasicAuth("direct-user", "direct-pass")

		require.Equal(t, "direct-user", getRequestRouteUser(req))
	})

	t.Run("proxy request does not fall back when proxy authorization is invalid", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://target.example.com/", nil)
		req.Host = "target.example.com"
		req.Header.Set("Proxy-Authorization", "Basic !!!")
		req.SetBasicAuth("direct-user", "direct-pass")

		require.Empty(t, getRequestRouteUser(req))
	})
}

func TestHTTPUnroutedRequestDoesNotReusePooledConn(t *testing.T) {
	type variant struct {
		name            string
		domain          string
		location        string
		routeByHTTPUser string
		requestPath     string
		requestHost     string
		proxyStyle      bool
	}

	variants := []variant{
		{
			name:        "plain domain",
			domain:      "private.example",
			requestPath: "/",
			requestHost: "private.example",
		},
		{
			name:            "route by http user",
			domain:          "private.example",
			routeByHTTPUser: "alice",
			requestPath:     "/",
			requestHost:     "private.example",
		},
		{
			name:        "location prefix",
			domain:      "private.example",
			location:    "/api",
			requestPath: "/api",
			requestHost: "private.example",
		},
		{
			name:        "wildcard domain",
			domain:      "*.example.com",
			requestPath: "/",
			requestHost: "test.example.com",
		},
		{
			name:        "proxy style absolute uri",
			domain:      "private.example",
			requestPath: "/",
			requestHost: "private.example",
			proxyStyle:  true,
		},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			var backendRequests atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				backendRequests.Add(1)
				_, _ = rw.Write([]byte("protected"))
			}))
			defer backend.Close()

			var dials atomic.Int32
			rp := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())
			require.NoError(t, rp.Register(RouteConfig{
				Domain:          tc.domain,
				Location:        tc.location,
				RouteByHTTPUser: tc.routeByHTTPUser,
				Username:        "alice",
				Password:        "secret",
				CreateConnFn: func(string) (net.Conn, error) {
					dials.Add(1)
					return net.Dial("tcp", backend.Listener.Addr().String())
				},
			}))

			first := newUnroutedTestRequest(tc.proxyStyle, tc.requestHost, tc.requestPath, true)
			recorder := httptest.NewRecorder()
			rp.ServeHTTP(recorder, first)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "protected", recorder.Body.String())
			require.Equal(t, int32(1), backendRequests.Load())
			require.Equal(t, int32(1), dials.Load())

			// The transport keeps idle backend connections under the route's internal
			// host name. A request that matches no route must not reuse one of them.
			pooledHost := tc.domain + "." +
				base64.StdEncoding.EncodeToString([]byte(tc.location)) + "." +
				base64.StdEncoding.EncodeToString([]byte(tc.routeByHTTPUser)) + "." +
				base64.StdEncoding.EncodeToString(nil)
			second := newUnroutedTestRequest(tc.proxyStyle, pooledHost, tc.requestPath, false)
			recorder = httptest.NewRecorder()
			rp.ServeHTTP(recorder, second)

			// Record every mismatch so a regression shows both the response and
			// whether the backend was reached.
			if recorder.Code != http.StatusNotFound {
				t.Errorf("unrouted request status = %d, want %d", recorder.Code, http.StatusNotFound)
			}
			if !bytes.Equal(recorder.Body.Bytes(), rp.notFoundPage.Content()) {
				t.Errorf("unrouted response body does not match the not-found page")
			}
			if got := backendRequests.Load(); got != 1 {
				t.Errorf("backend request count = %d, want 1", got)
			}
			if got := dials.Load(); got != 1 {
				t.Errorf("dial count = %d, want 1", got)
			}
		})
	}
}

func TestHTTPReverseProxyCustomNotFoundPageIsolated(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "404-a.html")
	pathB := filepath.Join(dir, "404-b.html")
	require.NoError(t, os.WriteFile(pathA, []byte("http-404-a"), 0o600))
	require.NoError(t, os.WriteFile(pathB, []byte("http-404-b"), 0o600))

	rpA := NewHTTPReverseProxy(HTTPReverseProxyOptions{NotFoundPagePath: pathA}, NewRouters())
	rpB := NewHTTPReverseProxy(HTTPReverseProxyOptions{NotFoundPagePath: pathB}, NewRouters())
	rpDefault := NewHTTPReverseProxy(HTTPReverseProxyOptions{}, NewRouters())

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 50 {
				for _, tc := range []struct {
					rp   *HTTPReverseProxy
					want string
				}{
					{rpA, "http-404-a"},
					{rpB, "http-404-b"},
					{rpDefault, NotFound},
				} {
					req := httptest.NewRequest(http.MethodGet, "/missing", nil)
					req.Host = "missing.example.com"
					rec := httptest.NewRecorder()
					tc.rp.ServeHTTP(rec, req)
					require.Equal(t, http.StatusNotFound, rec.Code)
					require.Equal(t, tc.want, rec.Body.String())
				}
			}
		})
	}
	wg.Wait()
}

func newUnroutedTestRequest(proxyStyle bool, host, path string, withAuth bool) *http.Request {
	if proxyStyle {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
		req.Host = host
		if withAuth {
			req.Header.Set("Proxy-Authorization", httppkg.BasicAuth("alice", "secret"))
		}
		return req
	}

	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	if withAuth {
		req.SetBasicAuth("alice", "secret")
	}
	return req
}

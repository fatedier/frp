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
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

// Stall the real dialer before it connects, using its own deadline and cancellation.
func blockDial(ctx context.Context, _, _ string, _ syscall.RawConn) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestHTTPProxyConnectDial(t *testing.T) {
	for _, tc := range []struct {
		name   string
		direct bool
		cancel bool
		want   time.Duration
	}{
		{"timeout", false, false, 30 * time.Second},
		{"handle cancellation", false, true, time.Second},
		{"request cancellation", true, true, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{})
				require.NoError(t, err)
				defer p.Close()
				hp := p.(*HTTPProxy)
				hp.dialer.ControlContext = blockDial

				client, server := net.Pipe()
				defer client.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				if tc.cancel {
					time.AfterFunc(time.Second, cancel)
				}
				const addr = "127.0.0.1:1234"
				if tc.direct {
					req, err := http.NewRequestWithContext(ctx, http.MethodConnect, "http://"+addr, nil)
					require.NoError(t, err)
					go hp.handleConnectReq(req, server)
				} else {
					go hp.Handle(ctx, &ConnectionInfo{Conn: server})
					_, err = io.WriteString(client, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
					require.NoError(t, err)
				}
				response, err := io.ReadAll(client)
				require.NoError(t, err)
				require.Equal(t, tc.want, time.Since(start))
				require.Contains(t, string(response), "HTTP/1.1 400 Bad Request\r\n")
			})
		})
	}
}

func TestTLS2RawTimeouts(t *testing.T) {
	p, err := NewTLS2RawPlugin(PluginContext{}, &v1.TLS2RawPluginOptions{LocalAddr: "127.0.0.1:1234"})
	require.NoError(t, err)
	defer p.Close()
	p.(*TLS2RawPlugin).dialer.ControlContext = blockDial

	for _, tc := range []struct {
		name   string
		dial   bool
		cancel bool
		want   time.Duration
	}{
		{"handshake timeout", false, false, 10 * time.Second},
		{"handshake cancellation", false, true, time.Second},
		{"dial timeout", true, false, 30 * time.Second},
		{"dial cancellation", true, true, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				defer client.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				if tc.cancel {
					time.AfterFunc(time.Second, cancel)
				}
				go p.Handle(ctx, &ConnectionInfo{Conn: server})
				if tc.dial {
					conn := tls.Client(client, &tls.Config{InsecureSkipVerify: true})
					require.NoError(t, conn.Handshake())
					client = conn
				}
				_, err := client.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, tc.want, time.Since(start))
			})
		})
	}
}

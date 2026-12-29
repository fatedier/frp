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

package net

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/transport"
)

func TestCheckAndEnableTLSServerConn(t *testing.T) {
	cfg, err := transport.NewServerTLSConfig("", "", "")
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		custom  bool
		timeout time.Duration
	}{
		{"custom", true, time.Second},
		{"standard", false, time.Second},
		{"zero timeout", false, 0},
		{"negative timeout", true, -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, peer := net.Pipe()
				defer server.Close()
				defer peer.Close()
				require.NoError(t, peer.SetDeadline(time.Now().Add(5*time.Second)))
				client := tls.Client(peer, &tls.Config{InsecureSkipVerify: true})
				done := make(chan error, 1)
				go func() {
					if tc.custom {
						if _, err := peer.Write([]byte{0x17}); err != nil {
							done <- err
							return
						}
					}
					done <- client.Handshake()
				}()

				conn, isTLS, custom, err := CheckAndEnableTLSServerConnWithTimeout(server, cfg, true, tc.timeout)
				require.NoError(t, err)
				require.True(t, isTLS)
				require.Equal(t, tc.custom, custom)
				require.True(t, conn.(*tls.Conn).ConnectionState().HandshakeComplete)
				require.NoError(t, <-done)

				// Both directions must still work past any deadline on the underlying pipe.
				time.Sleep(2 * time.Second)
				for _, pair := range [][2]net.Conn{{client, conn}, {conn, client}} {
					go func() {
						_, err := pair[0].Write([]byte("ping"))
						done <- err
					}()
					buf := make([]byte, 4)
					_, err := io.ReadFull(pair[1], buf)
					require.NoError(t, err)
					require.NoError(t, <-done)
					require.Equal(t, "ping", string(buf))
				}
			})
		})
	}
}

func TestCheckAndEnableTLSServerConnPlaintext(t *testing.T) {
	for _, tlsOnly := range []bool{false, true} {
		server, peer := net.Pipe()
		defer server.Close()
		go func() {
			defer peer.Close()
			_, _ = peer.Write([]byte("plain"))
		}()
		conn, isTLS, custom, err := CheckAndEnableTLSServerConnWithTimeout(server, nil, tlsOnly, time.Second)
		require.False(t, isTLS)
		require.False(t, custom)
		if tlsOnly {
			require.Error(t, err)
			require.Nil(t, conn)
			continue
		}
		require.NoError(t, err)
		buf := make([]byte, 5)
		_, err = io.ReadFull(conn, buf)
		require.NoError(t, err)
		require.Equal(t, "plain", string(buf))
	}
}

func TestCheckAndEnableTLSServerConnHandshakeFailure(t *testing.T) {
	const timeout = 50 * time.Millisecond
	for _, tc := range []struct {
		name, payload string
		want          time.Duration
	}{
		{"stalled", "\x17", timeout},
		{"invalid custom", "\x17bogus", timeout / 2},
		{"invalid standard", "\x16junk", timeout / 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ln, peer, _, handlerDone := newWebsocketPipe(t)
				server, err := ln.Accept()
				require.NoError(t, err)
				// Spend half the budget before the first byte and never read the close frame.
				go func() {
					time.Sleep(timeout / 2)
					_, _ = peer.Write([]byte(tc.payload))
				}()
				start := time.Now()
				conn, _, _, err := CheckAndEnableTLSServerConnWithTimeout(server, &tls.Config{}, false, timeout)
				require.Nil(t, conn)
				if tc.want == timeout {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					var headerErr tls.RecordHeaderError
					require.ErrorAs(t, err, &headerErr)
				}
				_ = server.Close()
				<-handlerDone
				require.Equal(t, tc.want, time.Since(start))
			})
		})
	}
}

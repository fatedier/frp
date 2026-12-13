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

package vhost

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMuxerCheckAuthCalledWhenAnyCredentialConfigured(t *testing.T) {
	tests := []struct {
		name       string
		username   string
		password   string
		wantCalled bool
	}{
		{
			name:       "no credentials configured",
			wantCalled: false,
		},
		{
			name:       "password only",
			password:   "secret",
			wantCalled: true,
		},
		{
			name:       "username only",
			username:   "alice",
			wantCalled: true,
		},
		{
			name:       "username and password",
			username:   "alice",
			password:   "secret",
			wantCalled: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var (
				gotCalled   bool
				gotUsername string
				gotPassword string
			)
			m := &Muxer{
				timeout:        time.Second,
				registryRouter: NewRouters(),
				vhostFunc: func(c net.Conn) (net.Conn, map[string]string, error) {
					return c, map[string]string{"Host": "example.com", "Path": "", "HTTPUser": ""}, nil
				},
			}
			m.SetCheckAuthFunc(func(_ net.Conn, username, password string, _ map[string]string) (bool, error) {
				gotCalled = true
				gotUsername = username
				gotPassword = password
				return true, nil
			})
			l, err := m.Listen(context.Background(), &RouteConfig{
				Domain:   "example.com",
				Username: test.username,
				Password: test.password,
			})
			require.NoError(t, err)
			defer l.Close()

			client, server := net.Pipe()
			defer client.Close()

			handled := make(chan struct{})
			go func() {
				defer close(handled)
				m.handle(server)
			}()

			accepted := make(chan net.Conn, 1)
			go func() {
				conn, err := l.Accept()
				if err == nil {
					accepted <- conn
				}
			}()

			select {
			case <-handled:
			case <-time.After(2 * time.Second):
				t.Fatal("muxer timed out while handling the connection")
			}

			require.Equal(t, test.wantCalled, gotCalled)
			if test.wantCalled {
				require.Equal(t, test.username, gotUsername)
				require.Equal(t, test.password, gotPassword)
			}

			select {
			case conn := <-accepted:
				_ = conn.Close()
			case <-time.After(2 * time.Second):
				t.Fatal("connection was not handed to the listener")
			}
		})
	}
}

func TestMuxerCheckAuthRunsBeforeSuccessHook(t *testing.T) {
	tests := []struct {
		name           string
		username       string
		password       string
		authOK         bool
		authErr        error
		hookErr        error
		wantCalls      []string
		wantAccepted   bool
		wantPeerClosed bool
	}{
		{
			name:           "auth denied skips successHook",
			username:       "alice",
			password:       "secret",
			authOK:         false,
			wantCalls:      []string{"checkAuth"},
			wantPeerClosed: true,
		},
		{
			name:           "auth error skips successHook",
			username:       "alice",
			password:       "secret",
			authOK:         true,
			authErr:        errors.New("auth failed"),
			wantCalls:      []string{"checkAuth"},
			wantPeerClosed: true,
		},
		{
			name:         "auth success calls checkAuth then successHook",
			username:     "alice",
			password:     "secret",
			authOK:       true,
			wantCalls:    []string{"checkAuth", "successHook"},
			wantAccepted: true,
		},
		{
			name:           "successHook error closes connection without accepting",
			username:       "alice",
			password:       "secret",
			authOK:         true,
			hookErr:        errors.New("hook failed"),
			wantCalls:      []string{"checkAuth", "successHook"},
			wantPeerClosed: true,
		},
		{
			name:         "no credentials configured skips checkAuth and runs successHook",
			wantCalls:    []string{"successHook"},
			wantAccepted: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			m := &Muxer{
				timeout:        time.Second,
				registryRouter: NewRouters(),
				vhostFunc: func(c net.Conn) (net.Conn, map[string]string, error) {
					return c, map[string]string{"Host": "example.com", "Path": "", "HTTPUser": ""}, nil
				},
			}
			m.SetCheckAuthFunc(func(_ net.Conn, _, _ string, _ map[string]string) (bool, error) {
				calls = append(calls, "checkAuth")
				return tc.authOK, tc.authErr
			})
			m.SetSuccessHookFunc(func(_ net.Conn, _ map[string]string) error {
				calls = append(calls, "successHook")
				return tc.hookErr
			})
			l, err := m.Listen(context.Background(), &RouteConfig{
				Domain:   "example.com",
				Username: tc.username,
				Password: tc.password,
			})
			require.NoError(t, err)

			accepted := make(chan net.Conn, 1)
			acceptDone := make(chan struct{})
			go func() {
				defer close(acceptDone)
				if conn, acceptErr := l.Accept(); acceptErr == nil {
					accepted <- conn
				}
			}()
			t.Cleanup(func() {
				_ = l.Close()
				<-acceptDone
				select {
				case conn := <-accepted:
					_ = conn.Close()
				default:
				}
			})

			client, server := net.Pipe()
			defer client.Close()
			require.NoError(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))

			handled := make(chan struct{})
			go func() {
				defer close(handled)
				m.handle(server)
			}()

			select {
			case <-handled:
			case <-time.After(2 * time.Second):
				t.Fatal("muxer timed out while handling the connection")
			}

			require.Equal(t, tc.wantCalls, calls)

			if tc.wantAccepted {
				select {
				case conn := <-accepted:
					_ = conn.Close()
				case <-time.After(2 * time.Second):
					t.Fatal("connection was not handed to the listener")
				}
			}

			if tc.wantPeerClosed {
				buf := make([]byte, 1)
				_, readErr := client.Read(buf)
				require.ErrorIs(t, readErr, io.EOF)
				require.Empty(t, accepted)
			}
		})
	}
}

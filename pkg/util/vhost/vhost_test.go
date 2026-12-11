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

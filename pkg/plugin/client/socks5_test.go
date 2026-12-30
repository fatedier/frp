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
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/proxy"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

type pipeDialer struct{ net.Conn }

func (d pipeDialer) Dial(string, string) (net.Conn, error) { return d.Conn, nil }

// dialSocks5Plugin connects a user to a target through the plugin.
// The returned channel is closed when the plugin is done with the connection.
func dialSocks5Plugin(t *testing.T) (userConn, targetConn net.Conn, handled <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	p, err := NewSocks5Plugin(PluginContext{}, &v1.Socks5PluginOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })

	pipeConn, workConn := net.Pipe()
	t.Cleanup(func() { _ = pipeConn.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Handle(context.Background(), &ConnectionInfo{Conn: workConn})
	}()

	dialer, err := proxy.SOCKS5("tcp", "", nil, pipeDialer{pipeConn})
	require.NoError(t, err)
	userConn, err = dialer.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	targetConn, err = ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = targetConn.Close() })
	return userConn, targetConn, done
}

func requireHandled(t *testing.T, handled <-chan struct{}) {
	t.Helper()
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin did not finish")
	}
}

func TestSocks5PluginClosesUserConnWhenTargetCloses(t *testing.T) {
	userConn, targetConn, handled := dialSocks5Plugin(t)

	_, err := targetConn.Write([]byte("bye"))
	require.NoError(t, err)
	require.NoError(t, targetConn.Close())

	require.NoError(t, userConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	got, err := io.ReadAll(userConn)
	require.NoError(t, err, "user connection was not closed")
	require.Equal(t, "bye", string(got))
	requireHandled(t, handled)
}

func TestSocks5PluginClosesTargetConnWhenUserCloses(t *testing.T) {
	userConn, targetConn, handled := dialSocks5Plugin(t)

	_, err := userConn.Write([]byte("bye"))
	require.NoError(t, err)
	require.NoError(t, userConn.Close())

	require.NoError(t, targetConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	got, err := io.ReadAll(targetConn)
	require.NoError(t, err)
	require.Equal(t, "bye", string(got))
	// The target keeps its side open, which must not keep the plugin busy.
	requireHandled(t, handled)
}

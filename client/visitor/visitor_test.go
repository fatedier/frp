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

package visitor

import (
	"bytes"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

type visitorDeadlineConn struct {
	net.Conn
	writes []time.Time
	reads  []time.Time
}

func (c *visitorDeadlineConn) SetWriteDeadline(d time.Time) error {
	c.writes = append(c.writes, d)
	return c.Conn.SetWriteDeadline(d)
}

func (c *visitorDeadlineConn) SetReadDeadline(d time.Time) error {
	c.reads = append(c.reads, d)
	return c.Conn.SetReadDeadline(d)
}

func TestDialRawVisitorConnWriteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout int64
		block   bool
	}{
		{"blocked", 1, true},
		{"cleared", 1, false},
		{"zero", 0, false},
		{"negative", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				raw, peer := net.Pipe()
				defer raw.Close()
				defer peer.Close()
				conn := &visitorDeadlineConn{Conn: raw}
				v := &BaseVisitor{
					clientCfg: &v1.ClientCommonConfig{Transport: v1.ClientTransportConfig{DialServerTimeout: tc.timeout}},
					helper: &visitorHelperImpl{connectServerFn: func() (*msg.Conn, error) {
						return msg.NewConn(conn, msg.NewV1ReadWriter(conn)), nil
					}},
				}
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					_, err := v.dialRawVisitorConn(&v1.VisitorBaseConfig{ServerName: "test"})
					done <- err
				}()
				if tc.block {
					time.Sleep(time.Second)
					synctest.Wait()
					require.Len(t, done, 1)
					require.ErrorContains(t, <-done, os.ErrDeadlineExceeded.Error())
					require.Empty(t, conn.reads)
				} else {
					require.NoError(t, msg.ReadMsgInto(peer, &msg.NewVisitorConn{}))
					synctest.Wait()
				}
				if tc.timeout > 0 {
					require.Equal(t, []time.Time{start.Add(time.Second), {}}, conn.writes)
				} else {
					require.Empty(t, conn.writes)
				}
				if !tc.block {
					require.NoError(t, msg.WriteMsg(peer, &msg.NewVisitorConnResp{}))
					require.NoError(t, <-done)
					require.Equal(t, []time.Time{start.Add(10 * time.Second), {}}, conn.reads)
				}
			})
		})
	}
}

func TestVisitorEncryptionBlockReload(t *testing.T) {
	vm := NewManager(t.Context(), "", &v1.ClientCommonConfig{}, nil, nil, nil)
	defer vm.Close()
	for _, secret := range []string{"first-secret", "updated-secret"} {
		cfg := &v1.STCPVisitorConfig{}
		cfg.Name = "visitor"
		cfg.SecretKey = secret
		cfg.Transport.UseEncryption = true
		vm.UpdateAll([]v1.VisitorConfigurer{cfg})
		vm.mu.RLock()
		current := vm.visitors[cfg.Name]
		vm.mu.RUnlock()
		visitor := current.(*STCPVisitor)
		require.NotNil(t, visitor.encBlock)

		var buf bytes.Buffer
		raw := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&buf, &buf, nil), nil)
		conn, err := visitor.wrapVisitorConn(raw, visitor.cfg.GetBaseConfig())
		require.NoError(t, err)
		peer, err := netpkg.WithEncryptionConn(raw, []byte(secret))
		require.NoError(t, err)
		_, err = io.WriteString(conn, "visitor request")
		require.NoError(t, err)
		got := make([]byte, len("visitor request"))
		_, err = io.ReadFull(peer, got)
		require.NoError(t, err)
		require.Equal(t, "visitor request", string(got))
		_, err = io.WriteString(peer, "visitor response")
		require.NoError(t, err)
		got = make([]byte, len("visitor response"))
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		require.Equal(t, "visitor response", string(got))
		require.NoError(t, conn.Close())
	}
}

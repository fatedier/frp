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
	"testing"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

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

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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestStaticFilePluginHeadRequest(t *testing.T) {
	require := require.New(t)

	dir := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(dir, "foo.txt"), []byte("hello"), 0o600))

	sp, err := NewStaticFilePlugin(PluginContext{}, &v1.StaticFilePluginOptions{LocalPath: dir})
	require.NoError(err)
	defer sp.Close()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	require.NoError(clientConn.SetDeadline(time.Now().Add(5 * time.Second)))
	sp.Handle(context.Background(), &ConnectionInfo{
		Conn:           serverConn,
		UnderlyingConn: serverConn,
	})

	req, err := http.NewRequest(http.MethodHead, "http://example.com/foo.txt", nil)
	require.NoError(err)
	require.NoError(req.Write(clientConn))

	resp, err := http.ReadResponse(bufio.NewReader(clientConn), req)
	require.NoError(err)
	defer resp.Body.Close()
	require.Equal(http.StatusOK, resp.StatusCode)
	require.EqualValues(len("hello"), resp.ContentLength)
}

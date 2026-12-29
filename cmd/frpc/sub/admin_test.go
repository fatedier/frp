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

package sub

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestAdminCommandsUseWebServerTLS(t *testing.T) {
	var paths []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)

	cfg := &v1.ClientCommonConfig{WebServer: v1.WebServerConfig{
		Addr: addr.IP.String(),
		Port: addr.Port,
		TLS:  &v1.TLSConfig{CertFile: "server.crt", KeyFile: "server.key"},
	}}
	require.NoError(t, StatusHandler(cfg))
	require.NoError(t, ReloadHandler(cfg))
	require.NoError(t, StopHandler(cfg))
	require.Equal(t, []string{"/api/status", "/api/reload", "/api/stop"}, paths)
}

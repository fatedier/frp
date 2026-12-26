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

package validation

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestValidateServerHTTPPluginTimeout(t *testing.T) {
	cfg := &v1.ServerConfig{HTTPPlugins: []v1.HTTPPluginOptions{
		{Ops: []string{"Login"}},
		{Ops: []string{"Ping"}, TimeoutSeconds: 7},
		{Ops: []string{"NewProxy"}, TimeoutSeconds: -1},
	}}
	require.NoError(t, cfg.Complete())
	require.Equal(t, 30, cfg.HTTPPlugins[0].TimeoutSeconds)
	require.Equal(t, 7, cfg.HTTPPlugins[1].TimeoutSeconds)
	require.Equal(t, -1, cfg.HTTPPlugins[2].TimeoutSeconds)

	validator := NewConfigValidator(nil)
	_, err := validator.ValidateServerConfig(cfg)
	require.ErrorContains(t, err, "httpPlugins[2].timeoutSeconds")
	cfg.HTTPPlugins[2].TimeoutSeconds = 0
	_, err = validator.ValidateServerConfig(cfg)
	require.NoError(t, err)
}

// TestValidateSSHPassthroughAddr covers the disabled default, valid SSH
// destinations and addresses that cannot identify a separate TCP service.
func TestValidateSSHPassthroughAddr(t *testing.T) {
	cfg := &v1.ServerConfig{BindPort: 22}
	require.NoError(t, cfg.Complete())
	validator := NewConfigValidator(nil)

	// A different host may use the same port as frps.
	for _, addr := range []string{"", "127.0.0.1:2222", "[::1]:2222", "192.0.2.1:22", "[fe80::1%eth0]:2222"} {
		cfg.SSHPassthroughAddr = addr
		_, err := validator.ValidateServerConfig(cfg)
		require.NoError(t, err, addr)
	}
	for _, addr := range []string{
		"127.0.0.1", ":2222", "localhost:2222", "127.0.0.1:0", "[::1]:65536",
		"0.0.0.0:2222", "[::]:2222", "[::%lo]:2222", "224.0.0.1:2222", "[ff02::1]:2222", "255.255.255.255:2222",
		"127.0.0.1:22", "[::1]:22", "[::ffff:127.0.0.1]:22",
	} {
		cfg.SSHPassthroughAddr = addr
		_, err := validator.ValidateServerConfig(cfg)
		require.ErrorContains(t, err, "sshPassthroughAddr", addr)
	}

	// Only link-local IPv6 addresses can identify different hosts by zone.
	cfg.BindAddr, cfg.SSHPassthroughAddr = "fe80::1%eth0", "[fe80::1%eth1]:22"
	_, err := validator.ValidateServerConfig(cfg)
	require.NoError(t, err)

	for _, tc := range []struct{ bind, target string }{
		{"192.0.2.1", "192.0.2.1:22"},
		{"::1", "[::1%lo]:22"},
		{"::1%lo", "[::1]:22"},
		{"fe80::1%eth0", "[fe80::1%eth0]:22"},
	} {
		cfg.BindAddr, cfg.SSHPassthroughAddr = tc.bind, tc.target
		_, err := validator.ValidateServerConfig(cfg)
		require.ErrorContains(t, err, "sshPassthroughAddr", tc.target)
	}
}

func TestValidateServerConfigMaxPoolCount(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxPoolCount int64
		wantErr      bool
	}{
		{name: "negative", maxPoolCount: -1, wantErr: true},
		{name: "zero", maxPoolCount: 0},
		{name: "positive", maxPoolCount: 5},
		{name: "maximum int64", maxPoolCount: math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validServerConfigWithAuth(v1.AuthServerConfig{Method: v1.AuthMethodToken})
			cfg.Transport.MaxPoolCount = tc.maxPoolCount
			require.NoError(t, cfg.Complete())

			_, err := NewConfigValidator(nil).ValidateServerConfig(cfg)
			if tc.wantErr {
				require.ErrorContains(t, err, "invalid transport.maxPoolCount")
				require.ErrorContains(t, err, "must be non-negative")
				return
			}
			require.NoError(t, err)
		})
	}
}

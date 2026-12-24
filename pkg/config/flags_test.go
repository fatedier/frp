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

package config

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestRegisterServerConfigFlagsDashboardTLSMode(t *testing.T) {
	buildCmd := func() (*cobra.Command, *v1.ServerConfig) {
		cfg := &v1.ServerConfig{}
		cmd := &cobra.Command{}
		RegisterServerConfigFlags(cmd, cfg)
		return cmd, cfg
	}

	t.Run("enabled with value", func(t *testing.T) {
		cmd, cfg := buildCmd()
		cmd.SetArgs([]string{
			"--dashboard_tls_mode=true",
			"--dashboard_tls_cert_file=/tmp/cert.pem",
			"--dashboard_tls_key_file=/tmp/key.pem",
		})
		require.NoError(t, cmd.Execute())
		require.NotNil(t, cfg.WebServer.TLS)
		require.Equal(t, "/tmp/cert.pem", cfg.WebServer.TLS.CertFile)
		require.Equal(t, "/tmp/key.pem", cfg.WebServer.TLS.KeyFile)
	})

	t.Run("disabled", func(t *testing.T) {
		cmd, cfg := buildCmd()
		cmd.SetArgs([]string{"--dashboard_tls_mode=false"})
		require.NoError(t, cmd.Execute())
		require.Nil(t, cfg.WebServer.TLS)
	})

	t.Run("not set", func(t *testing.T) {
		cmd, cfg := buildCmd()
		cmd.SetArgs(nil)
		require.NoError(t, cmd.Execute())
		require.Nil(t, cfg.WebServer.TLS)
	})
}

func TestBoolFuncFlagSet(t *testing.T) {
	var called string
	f := &BoolFuncFlag{
		TrueFunc:  func() { called = "true" },
		FalseFunc: func() { called = "false" },
	}

	require.NoError(t, f.Set("true"))
	require.Equal(t, "true", called)

	require.NoError(t, f.Set("false"))
	require.Equal(t, "false", called)

	require.Error(t, f.Set("not-a-bool"))
}

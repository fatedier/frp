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
		cmd.SetGlobalNormalizationFunc(WordSepNormalizeFunc)
		return cmd, cfg
	}

	const (
		mode = "--dashboard_tls_mode"
		cert = "--dashboard_tls_cert_file=/tmp/cert.pem"
		key  = "--dashboard_tls_key_file=/tmp/key.pem"
	)
	withFiles := &v1.TLSConfig{CertFile: "/tmp/cert.pem", KeyFile: "/tmp/key.pem"}
	for _, tc := range []struct {
		name    string
		args    []string
		wantTLS *v1.TLSConfig
	}{
		{"not set", nil, nil},
		{"enabled with value", []string{mode + "=true", cert, key}, withFiles},
		{"bare", []string{mode}, &v1.TLSConfig{}},
		{"bare before cert and key", []string{mode, cert, key}, withFiles},
		{"disabled before cert and key", []string{mode + "=false", cert, key}, nil},
		{"enabled then disabled", []string{mode + "=true", mode + "=false"}, nil},
		{"bare then disabled", []string{mode, mode + "=false"}, nil},
		{"disabled then enabled", []string{mode + "=false", cert, key, mode}, withFiles},
		{"re-enabled", []string{mode, cert, mode + "=false", key, mode}, withFiles},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, cfg := buildCmd()
			require.NoError(t, cmd.ParseFlags(tc.args))
			require.Equal(t, tc.wantTLS, cfg.WebServer.TLS)
		})
	}

	t.Run("bare before positional argument", func(t *testing.T) {
		cmd, cfg := buildCmd()
		require.NoError(t, cmd.ParseFlags([]string{mode, "false"}))
		require.NotNil(t, cfg.WebServer.TLS)
		require.Equal(t, []string{"false"}, cmd.Flags().Args())
	})

	t.Run("boolean defaults and help", func(t *testing.T) {
		cmd, _ := buildCmd()
		flags := cmd.PersistentFlags()
		flag := flags.Lookup("dashboard_tls_mode")
		require.NotNil(t, flag)
		require.Equal(t, "false", flag.DefValue)
		require.Equal(t, "true", flag.NoOptDefVal)
		require.Regexp(t, `(?m)^\s*--dashboard-tls-mode\s+if enable dashboard tls mode$`, flags.FlagUsages())
	})
}

func TestBoolFuncFlagSet(t *testing.T) {
	var called string
	f := &BoolFuncFlag{
		TrueFunc:  func() { called = "true" },
		FalseFunc: func() { called = "false" },
	}

	require.Equal(t, "bool", f.Type())
	require.Equal(t, "false", f.String())

	require.NoError(t, f.Set("true"))
	require.Equal(t, "true", called)
	require.Equal(t, "true", f.String())

	called = ""
	require.Error(t, f.Set("not-a-bool"))
	require.Empty(t, called)
	require.Equal(t, "true", f.String())

	require.NoError(t, f.Set("false"))
	require.Equal(t, "false", called)
	require.Equal(t, "false", f.String())
}

func TestBoolFuncFlagNilCallbacks(t *testing.T) {
	f := &BoolFuncFlag{}
	require.NoError(t, f.Set("1"))
	require.Equal(t, "true", f.String())
	require.NoError(t, f.Set("0"))
	require.Equal(t, "false", f.String())
}

func TestServerFlagsProxyBindAddrDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no flags", want: "0.0.0.0"},
		{name: "follows bind_addr", args: []string{"--bind_addr=127.0.0.1"}, want: "127.0.0.1"},
		{name: "explicit", args: []string{"--bind_addr=127.0.0.1", "--proxy_bind_addr=0.0.0.0"}, want: "0.0.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := v1.ServerConfig{}
			cmd := &cobra.Command{}
			RegisterServerConfigFlags(cmd, &cfg)
			require.NoError(t, cmd.ParseFlags(tc.args))
			require.NoError(t, cfg.Complete())
			require.Equal(t, tc.want, cfg.ProxyBindAddr)
		})
	}
}

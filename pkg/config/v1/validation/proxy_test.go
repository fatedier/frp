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
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestValidateProxyConfigurerTypes(t *testing.T) {
	for _, typ := range []v1.ProxyType{v1.ProxyTypeTCP, v1.ProxyTypeUDP, v1.ProxyTypeSTCP, v1.ProxyTypeXTCP, v1.ProxyTypeSUDP} {
		cfg := v1.NewProxyConfigurerByType(typ)
		cfg.Complete()
		cfg.GetBaseConfig().Name = "test"
		require.NoError(t, ValidateProxyConfigurerForClient(cfg), typ)
		require.NoError(t, ValidateProxyConfigurerForServer(cfg, nil), typ)
	}

	for _, typ := range []v1.ProxyType{v1.ProxyTypeHTTP, v1.ProxyTypeHTTPS} {
		cfg := v1.NewProxyConfigurerByType(typ)
		cfg.Complete()
		cfg.GetBaseConfig().Name = "test"
		require.EqualError(t, ValidateProxyConfigurerForClient(cfg), "subdomain and custom domains should not be both empty", typ)
	}

	unknown := &struct{ v1.TCPProxyConfig }{}
	unknown.Complete()
	require.EqualError(t, ValidateProxyConfigurerForClient(unknown), "name should not be empty")
	unknown.Name = "test"
	require.EqualError(t, ValidateProxyConfigurerForClient(unknown), "unknown proxy config type")
	require.EqualError(t, ValidateProxyConfigurerForServer(unknown, nil), "unknown proxy config type")
}

func TestValidateDomainConfigForServerRejectsSubdomainHostCaseInsensitively(t *testing.T) {
	tests := []struct {
		name          string
		subDomainHost string
		customDomain  string
		wantErr       bool
	}{
		{
			name:          "lowercase subdomain",
			subDomainHost: "frp.example.com",
			customDomain:  "victim.frp.example.com",
			wantErr:       true,
		},
		{
			name:          "mixed case custom domain",
			subDomainHost: "frp.example.com",
			customDomain:  "victim.FRP.example.com",
			wantErr:       true,
		},
		{
			name:          "mixed case wildcard domain",
			subDomainHost: "frp.example.com",
			customDomain:  "*.FRP.example.com",
			wantErr:       true,
		},
		{
			name:          "mixed case subdomain host",
			subDomainHost: "FRP.Example.Com",
			customDomain:  "victim.frp.example.com",
			wantErr:       true,
		},
		{
			name:          "external domain",
			subDomainHost: "frp.example.com",
			customDomain:  "victim.example.net",
		},
		{
			name:          "trailing dot custom domain",
			subDomainHost: "frp.example.com",
			customDomain:  "victim.frp.example.com.",
			wantErr:       true,
		},
		{
			name:          "trailing dot subdomain host",
			subDomainHost: "frp.example.com.",
			customDomain:  "victim.frp.example.com",
			wantErr:       true,
		},
		{
			name:          "trailing dot wildcard domain",
			subDomainHost: "frp.example.com",
			customDomain:  "*.frp.example.com.",
			wantErr:       true,
		},
		{
			name:          "mixed case trailing dot domains",
			subDomainHost: "FRP.Example.Com.",
			customDomain:  "victim.FRP.example.com.",
			wantErr:       true,
		},
		{
			name:          "external trailing dot domain",
			subDomainHost: "frp.example.com",
			customDomain:  "victim.example.net.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDomainConfigForServer(
				&v1.DomainConfig{CustomDomains: []string{tt.customDomain}},
				&v1.ServerConfig{SubDomainHost: tt.subDomainHost},
			)
			if tt.wantErr {
				require.ErrorContains(t, err, "should not belong to subdomain host")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateProxyConfigurerForServerRequiresDomain(t *testing.T) {
	serverCfg := &v1.ServerConfig{
		VhostHTTPPort:         80,
		VhostHTTPSPort:        443,
		TCPMuxHTTPConnectPort: 1337,
		SubDomainHost:         "frp.example.com",
	}
	tests := []struct {
		name    string
		domains v1.DomainConfig
		wantErr bool
	}{
		{name: "no domains", wantErr: true},
		{name: "blank custom domain", domains: v1.DomainConfig{CustomDomains: []string{""}}, wantErr: true},
		{name: "blank and valid custom domains", domains: v1.DomainConfig{CustomDomains: []string{"", "example.com"}}},
		{name: "subdomain only", domains: v1.DomainConfig{SubDomain: "test"}},
	}

	for _, tt := range tests {
		for typ, cfg := range map[v1.ProxyType]v1.ProxyConfigurer{
			v1.ProxyTypeHTTP:   &v1.HTTPProxyConfig{DomainConfig: tt.domains},
			v1.ProxyTypeHTTPS:  &v1.HTTPSProxyConfig{DomainConfig: tt.domains},
			v1.ProxyTypeTCPMUX: &v1.TCPMuxProxyConfig{DomainConfig: tt.domains, Multiplexer: string(v1.TCPMultiplexerHTTPConnect)},
		} {
			t.Run(string(typ)+" "+tt.name, func(t *testing.T) {
				err := ValidateProxyConfigurerForServer(cfg, serverCfg)
				if tt.wantErr {
					require.EqualError(t, err, "subdomain and custom domains should not be both empty")
					return
				}
				require.NoError(t, err)
			})
		}
	}
}

func TestValidateAnnotationsQualifiedName(t *testing.T) {
	require.NoError(t, ValidateAnnotations(map[string]string{
		"frp.e2e.test/foo":       "value1",
		"app.kubernetes.io/name": "value2",
	}))
	// The call site lowercases keys before validation.
	require.NoError(t, ValidateAnnotations(map[string]string{"Example.COM/MyName": "value"}))

	err := ValidateAnnotations(map[string]string{"bad key": "value"})
	require.ErrorContains(t, err, "annotation key bad key is invalid: name part must consist of alphanumeric characters")

	err = ValidateAnnotations(map[string]string{"example.com/": "value"})
	require.ErrorContains(t, err, "name part must be non-empty")
}

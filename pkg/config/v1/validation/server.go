// Copyright 2023 The frp Authors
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
	"fmt"
	"net/netip"
	"slices"

	"github.com/samber/lo"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

// ValidateServerConfig checks a completed frps configuration and collects
// errors so the operator can correct them in one pass.
func (v *ConfigValidator) ValidateServerConfig(c *v1.ServerConfig) (Warning, error) {
	var (
		warnings Warning
		errs     error
	)
	if !slices.Contains(SupportedAuthMethods, c.Auth.Method) {
		errs = AppendError(errs, fmt.Errorf("invalid auth method, optional values are %v", SupportedAuthMethods))
	}
	if !lo.Every(SupportedAuthAdditionalScopes, c.Auth.AdditionalScopes) {
		errs = AppendError(errs, fmt.Errorf("invalid auth additional scopes, optional values are %v", SupportedAuthAdditionalScopes))
	}

	errs = AppendError(errs, v.validateAuthTokenSource(c.Auth.Token, c.Auth.TokenSource))

	if err := validateLogConfig(&c.Log); err != nil {
		errs = AppendError(errs, err)
	}

	if err := validateWebServerConfig(&c.WebServer); err != nil {
		errs = AppendError(errs, err)
	}
	if err := validateMetricsServerConfig(&c.MetricsServer, &c.WebServer); err != nil {
		errs = AppendError(errs, err)
	}
	if c.Transport.TLS.UseSystemCa {
		errs = AppendError(errs, fmt.Errorf("transport.tls.useSystemCa is only supported in frpc transport.tls"))
	}

	errs = AppendError(errs, ValidatePort(c.BindPort, "bindPort"))
	errs = AppendError(errs, validateSSHPassthroughAddr(c))
	errs = AppendError(errs, ValidatePort(c.KCPBindPort, "kcpBindPort"))
	errs = AppendError(errs, ValidatePort(c.QUICBindPort, "quicBindPort"))
	errs = AppendError(errs, ValidatePort(c.VhostHTTPPort, "vhostHTTPPort"))
	errs = AppendError(errs, ValidatePort(c.VhostHTTPSPort, "vhostHTTPSPort"))
	errs = AppendError(errs, ValidatePort(c.TCPMuxHTTPConnectPort, "tcpMuxHTTPConnectPort"))
	if c.Transport.MaxPoolCount < 0 {
		errs = AppendError(errs, fmt.Errorf("invalid transport.maxPoolCount, must be non-negative"))
	}

	for i, p := range c.HTTPPlugins {
		if p.TimeoutSeconds < 0 {
			errs = AppendError(errs, fmt.Errorf("invalid httpPlugins[%d].timeoutSeconds, must be non-negative", i))
		}
		if !lo.Every(SupportedHTTPPluginOps, p.Ops) {
			errs = AppendError(errs, fmt.Errorf("invalid http plugin ops, optional values are %v", SupportedHTTPPluginOps))
		}
	}
	return warnings, errs
}

// validateSSHPassthroughAddr requires a fixed TCP destination and rejects
// forwarding loops that can be identified from the configured addresses.
func validateSSHPassthroughAddr(c *v1.ServerConfig) error {
	if c.SSHPassthroughAddr == "" {
		return nil
	}
	dst, err := netip.ParseAddrPort(c.SSHPassthroughAddr)
	bind, _ := netip.ParseAddr(c.BindAddr)
	bind, ip := bind.Unmap(), dst.Addr().Unmap()
	// An interface zone distinguishes link-local addresses, but adding one
	// to a loopback address must not hide a forwarding loop.
	if !ip.IsLinkLocalUnicast() {
		bind, ip = bind.WithZone(""), ip.WithZone("")
	}
	unicast := ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsGlobalUnicast()
	if err != nil || dst.Port() == 0 || !unicast {
		return fmt.Errorf("sshPassthroughAddr must specify a unicast IP and port (1-65535)")
	}
	if int(dst.Port()) == c.BindPort && (bind == ip || (bind.IsUnspecified() && ip.IsLoopback())) {
		return fmt.Errorf("sshPassthroughAddr must not point back to bindPort")
	}
	return nil
}

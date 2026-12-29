package client

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fatedier/frp/client/configmgmt"
	"github.com/fatedier/frp/pkg/config/source"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/policy/security"
	"github.com/fatedier/frp/pkg/vnet"
)

func newTestRawTCPProxyConfig(name string) *v1.TCPProxyConfig {
	return &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{
			Name: name,
			Type: "tcp",
			ProxyBackend: v1.ProxyBackend{
				LocalPort: 10080,
			},
		},
	}
}

func newTestVirtualNetProxyConfig(name string) *v1.STCPProxyConfig {
	return &v1.STCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{
			Name: name,
			Type: "stcp",
			ProxyBackend: v1.ProxyBackend{
				Plugin: v1.TypedClientPluginOptions{
					Type:                v1.PluginVirtualNet,
					ClientPluginOptions: &v1.VirtualNetPluginOptions{Type: v1.PluginVirtualNet},
				},
			},
		},
	}
}

func newTestVirtualNetVisitorConfig(name string) *v1.STCPVisitorConfig {
	return &v1.STCPVisitorConfig{
		VisitorBaseConfig: v1.VisitorBaseConfig{
			Name:       name,
			Type:       "stcp",
			ServerName: "vnet-server",
			SecretKey:  "secret",
			BindPort:   -1,
			Plugin: v1.TypedVisitorPluginOptions{
				Type: v1.VisitorPluginVirtualNet,
				VisitorPluginOptions: &v1.VirtualNetVisitorPluginOptions{
					Type:          v1.VisitorPluginVirtualNet,
					DestinationIP: "100.86.0.1",
				},
			},
		},
	}
}

func TestServiceConfigManagerReloadVirtualNetRuntimeDependency(t *testing.T) {
	const runtimeErr = "VirtualNet-dependent configuration requires a VirtualNet runtime enabled at startup"

	tests := []struct {
		name                  string
		startupVirtualNetAddr string
		nextConfig            string
		wantRuntimeDependency bool
	}{
		{
			name:       "unrelated common config",
			nextConfig: `serverAddr = "0.0.0.0"`,
		},
		{
			name: "VirtualNet address without startup runtime",
			nextConfig: `featureGates = { VirtualNet = true }
virtualNet.address = "100.86.0.4/24"
`,
			wantRuntimeDependency: true,
		},
		{
			name: "VirtualNet proxy without startup runtime",
			nextConfig: `[[proxies]]
name = "vnet-proxy"
type = "stcp"
secretKey = "secret"
[proxies.plugin]
type = "virtual_net"
`,
			wantRuntimeDependency: true,
		},
		{
			name: "VirtualNet visitor without startup runtime",
			nextConfig: `[[visitors]]
name = "vnet-visitor"
type = "stcp"
serverName = "vnet-server"
secretKey = "secret"
bindPort = -1
[visitors.plugin]
type = "virtual_net"
destinationIP = "100.86.0.1"
`,
			wantRuntimeDependency: true,
		},
		{
			name:                  "existing VirtualNet startup runtime",
			startupVirtualNetAddr: "100.86.0.4/24",
			nextConfig: `featureGates = { VirtualNet = true }
virtualNet.address = "100.86.0.5/24"
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := &v1.ClientCommonConfig{}
			if tc.startupVirtualNetAddr != "" {
				current.FeatureGates = map[string]bool{"VirtualNet": true}
				current.VirtualNet.Address = tc.startupVirtualNetAddr
			}
			if err := current.Complete(); err != nil {
				t.Fatalf("complete current config: %v", err)
			}

			configFile := filepath.Join(t.TempDir(), "frpc.toml")
			if err := os.WriteFile(configFile, []byte(tc.nextConfig), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			configSource := source.NewConfigSource()
			aggregator := source.NewAggregator(configSource)
			svr := &Service{
				common:         current,
				reloadCommon:   current,
				configFilePath: configFile,
				unsafeFeatures: security.NewUnsafeFeatures(nil),
				aggregator:     aggregator,
				configSource:   configSource,
			}
			if tc.startupVirtualNetAddr != "" {
				svr.vnetController = vnet.NewController(current.VirtualNet)
			}

			err := (&serviceConfigManager{svr: svr}).ReloadFromFile(true)
			if tc.wantRuntimeDependency {
				if !errors.Is(err, configmgmt.ErrApplyConfig) || !strings.Contains(err.Error(), runtimeErr) {
					t.Fatalf("expected VirtualNet runtime dependency error, got: %v", err)
				}
				return
			}

			if err != nil {
				t.Fatalf("reload config: %v", err)
			}
			if svr.common != current {
				t.Fatal("reload should not replace startup common config")
			}
			if tc.startupVirtualNetAddr == "" && svr.vnetController != nil {
				t.Fatal("reload should not enable startup-only VirtualNet runtime state")
			}
		})
	}
}

func TestServiceConfigManagerReloadVirtualNetRuntimeDependencyUsesMergedSources(t *testing.T) {
	const runtimeErr = "VirtualNet-dependent configuration requires a VirtualNet runtime enabled at startup"

	tests := []struct {
		name                  string
		nextConfig            string
		storeProxy            v1.ProxyConfigurer
		storeVisitor          v1.VisitorConfigurer
		wantRuntimeDependency bool
		wantProxyPlugin       string
	}{
		{
			name:                  "Store VirtualNet proxy is rejected",
			nextConfig:            `serverAddr = "0.0.0.0"`,
			storeProxy:            newTestVirtualNetProxyConfig("store-vnet"),
			wantRuntimeDependency: true,
		},
		{
			name:                  "Store VirtualNet visitor is rejected",
			nextConfig:            `serverAddr = "0.0.0.0"`,
			storeVisitor:          newTestVirtualNetVisitorConfig("store-vnet"),
			wantRuntimeDependency: true,
		},
		{
			name: "Store VirtualNet proxy overrides file proxy",
			nextConfig: `[[proxies]]
name = "shared"
type = "tcp"
localPort = 10080
remotePort = 10081
`,
			storeProxy:            newTestVirtualNetProxyConfig("shared"),
			wantRuntimeDependency: true,
		},
		{
			name: "Store non-VirtualNet proxy overrides file VirtualNet proxy",
			nextConfig: `[[proxies]]
name = "shared"
type = "stcp"
secretKey = "secret"
[proxies.plugin]
type = "virtual_net"
`,
			storeProxy:      newTestRawTCPProxyConfig("shared"),
			wantProxyPlugin: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := &v1.ClientCommonConfig{}
			if err := current.Complete(); err != nil {
				t.Fatalf("complete current config: %v", err)
			}

			configFile := filepath.Join(t.TempDir(), "frpc.toml")
			if err := os.WriteFile(configFile, []byte(tc.nextConfig), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			storeSource, err := source.NewStoreSource(source.StoreSourceConfig{
				Path: filepath.Join(t.TempDir(), "store.json"),
			})
			if err != nil {
				t.Fatalf("new store source: %v", err)
			}
			if tc.storeProxy != nil {
				if err := storeSource.AddProxy(tc.storeProxy); err != nil {
					t.Fatalf("add store proxy: %v", err)
				}
			}
			if tc.storeVisitor != nil {
				if err := storeSource.AddVisitor(tc.storeVisitor); err != nil {
					t.Fatalf("add store visitor: %v", err)
				}
			}

			configSource := source.NewConfigSource()
			aggregator := source.NewAggregator(configSource)
			aggregator.SetStoreSource(storeSource)
			svr := &Service{
				common:         current,
				reloadCommon:   current,
				configFilePath: configFile,
				unsafeFeatures: security.NewUnsafeFeatures(nil),
				aggregator:     aggregator,
				configSource:   configSource,
				storeSource:    storeSource,
			}

			err = (&serviceConfigManager{svr: svr}).ReloadFromFile(true)
			if tc.wantRuntimeDependency {
				if !errors.Is(err, configmgmt.ErrApplyConfig) || !strings.Contains(err.Error(), runtimeErr) {
					t.Fatalf("expected VirtualNet runtime dependency error, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("reload config: %v", err)
			}

			if len(svr.proxyCfgs) != 1 {
				t.Fatalf("expected one applied proxy, got %d", len(svr.proxyCfgs))
			}
			if got := svr.proxyCfgs[0].GetBaseConfig().Plugin.Type; got != tc.wantProxyPlugin {
				t.Fatalf("unexpected applied proxy plugin: %q", got)
			}
		})
	}
}

func TestServiceConfigManagerCreateStoreProxyConflict(t *testing.T) {
	storeSource, err := source.NewStoreSource(source.StoreSourceConfig{
		Path: filepath.Join(t.TempDir(), "store.json"),
	})
	if err != nil {
		t.Fatalf("new store source: %v", err)
	}
	if err := storeSource.AddProxy(newTestRawTCPProxyConfig("p1")); err != nil {
		t.Fatalf("seed proxy: %v", err)
	}

	agg := source.NewAggregator(source.NewConfigSource())
	agg.SetStoreSource(storeSource)

	mgr := &serviceConfigManager{
		svr: &Service{
			aggregator:   agg,
			configSource: agg.ConfigSource(),
			storeSource:  storeSource,
			reloadCommon: &v1.ClientCommonConfig{},
		},
	}

	_, err = mgr.CreateStoreProxy(newTestRawTCPProxyConfig("p1"))
	if err == nil {
		t.Fatal("expected conflict error")
	}
	if !errors.Is(err, configmgmt.ErrConflict) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServiceConfigManagerCreateStoreProxyKeepsStoreOnReloadFailure(t *testing.T) {
	storeSource, err := source.NewStoreSource(source.StoreSourceConfig{
		Path: filepath.Join(t.TempDir(), "store.json"),
	})
	if err != nil {
		t.Fatalf("new store source: %v", err)
	}

	mgr := &serviceConfigManager{
		svr: &Service{
			storeSource:  storeSource,
			reloadCommon: &v1.ClientCommonConfig{},
		},
	}

	_, err = mgr.CreateStoreProxy(newTestRawTCPProxyConfig("p1"))
	if err == nil {
		t.Fatal("expected apply config error")
	}
	if !errors.Is(err, configmgmt.ErrApplyConfig) {
		t.Fatalf("unexpected error: %v", err)
	}
	if storeSource.GetProxy("p1") == nil {
		t.Fatal("proxy should remain in store after reload failure")
	}
}

func TestServiceConfigManagerCreateStoreProxyStoreDisabled(t *testing.T) {
	mgr := &serviceConfigManager{
		svr: &Service{
			reloadCommon: &v1.ClientCommonConfig{},
		},
	}

	_, err := mgr.CreateStoreProxy(newTestRawTCPProxyConfig("p1"))
	if err == nil {
		t.Fatal("expected store disabled error")
	}
	if !errors.Is(err, configmgmt.ErrStoreDisabled) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServiceConfigManagerCreateStoreProxyDoesNotPersistRuntimeDefaults(t *testing.T) {
	storeSource, err := source.NewStoreSource(source.StoreSourceConfig{
		Path: filepath.Join(t.TempDir(), "store.json"),
	})
	if err != nil {
		t.Fatalf("new store source: %v", err)
	}
	agg := source.NewAggregator(source.NewConfigSource())
	agg.SetStoreSource(storeSource)

	mgr := &serviceConfigManager{
		svr: &Service{
			aggregator:   agg,
			configSource: agg.ConfigSource(),
			storeSource:  storeSource,
			reloadCommon: &v1.ClientCommonConfig{},
		},
	}

	persisted, err := mgr.CreateStoreProxy(newTestRawTCPProxyConfig("raw-proxy"))
	if err != nil {
		t.Fatalf("create store proxy: %v", err)
	}
	if persisted == nil {
		t.Fatal("expected persisted proxy to be returned")
	}

	got := storeSource.GetProxy("raw-proxy")
	if got == nil {
		t.Fatal("proxy not found in store")
	}
	if got.GetBaseConfig().LocalIP != "" {
		t.Fatalf("localIP was persisted with runtime default: %q", got.GetBaseConfig().LocalIP)
	}
	if got.GetBaseConfig().Transport.BandwidthLimitMode != "" {
		t.Fatalf("bandwidthLimitMode was persisted with runtime default: %q", got.GetBaseConfig().Transport.BandwidthLimitMode)
	}
}

func newTestRawXTCPVisitorConfig(name string) *v1.XTCPVisitorConfig {
	return &v1.XTCPVisitorConfig{
		VisitorBaseConfig: v1.VisitorBaseConfig{
			Name:       name,
			Type:       string(v1.VisitorTypeXTCP),
			ServerName: "xtcp-server",
			BindPort:   6000,
		},
	}
}

func TestServiceConfigManagerReloadXTCPVisitorValidation(t *testing.T) {
	tests := []struct {
		name       string
		configBody string
		wantErr    string
	}{
		{
			name: "zero and omitted values completed with defaults",
			configBody: `serverAddr = "0.0.0.0"

[[visitors]]
name = "xtcp-default"
type = "xtcp"
serverName = "xtcp-server"
bindPort = 6000
keepTunnelOpen = true
maxRetriesAnHour = 0
minRetryInterval = 0
fallbackTimeoutMs = 0
`,
		},
		{
			name: "negative minRetryInterval rejected",
			configBody: `serverAddr = "0.0.0.0"

[[visitors]]
name = "xtcp-neg-interval"
type = "xtcp"
serverName = "xtcp-server"
bindPort = 6000
keepTunnelOpen = true
minRetryInterval = -1
`,
			wantErr: "minRetryInterval must be non-negative",
		},
		{
			name: "negative maxRetriesAnHour rejected",
			configBody: `serverAddr = "0.0.0.0"

[[visitors]]
name = "xtcp-neg-retries"
type = "xtcp"
serverName = "xtcp-server"
bindPort = 6000
keepTunnelOpen = true
maxRetriesAnHour = -2
`,
			wantErr: "maxRetriesAnHour must be non-negative",
		},
		{
			name: "negative fallbackTimeoutMs rejected",
			configBody: `serverAddr = "0.0.0.0"

[[visitors]]
name = "xtcp-neg-fallback"
type = "xtcp"
serverName = "xtcp-server"
bindPort = 6000
fallbackTimeoutMs = -10
`,
			wantErr: "fallbackTimeoutMs must be non-negative",
		},
	}

	if strconv.IntSize >= 64 {
		tests = append(tests, struct {
			name       string
			configBody string
			wantErr    string
		}{
			name: "overflow minRetryInterval rejected",
			configBody: `serverAddr = "0.0.0.0"

[[visitors]]
name = "xtcp-overflow-interval"
type = "xtcp"
serverName = "xtcp-server"
bindPort = 6000
keepTunnelOpen = true
minRetryInterval = 9223372037
`,
			wantErr: "minRetryInterval must not exceed",
		})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := &v1.ClientCommonConfig{}
			if err := current.Complete(); err != nil {
				t.Fatalf("complete current config: %v", err)
			}

			configFile := filepath.Join(t.TempDir(), "frpc.toml")
			if err := os.WriteFile(configFile, []byte(tc.configBody), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			configSource := source.NewConfigSource()
			aggregator := source.NewAggregator(configSource)
			svr := &Service{
				common:         current,
				reloadCommon:   current,
				configFilePath: configFile,
				unsafeFeatures: security.NewUnsafeFeatures(nil),
				aggregator:     aggregator,
				configSource:   configSource,
			}

			err := (&serviceConfigManager{svr: svr}).ReloadFromFile(true)
			if tc.wantErr != "" {
				if !errors.Is(err, configmgmt.ErrInvalidArgument) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected invalid argument containing %q, got: %v", tc.wantErr, err)
				}
				if len(svr.visitorCfgs) != 0 {
					t.Fatalf("invalid reload should not apply visitors, got %d", len(svr.visitorCfgs))
				}
				return
			}
			if err != nil {
				t.Fatalf("reload config: %v", err)
			}
			if len(svr.visitorCfgs) != 1 {
				t.Fatalf("expected 1 visitor, got %d", len(svr.visitorCfgs))
			}
			xtcpCfg, ok := svr.visitorCfgs[0].(*v1.XTCPVisitorConfig)
			if !ok {
				t.Fatalf("expected *v1.XTCPVisitorConfig, got %T", svr.visitorCfgs[0])
			}
			if xtcpCfg.MaxRetriesAnHour != 8 || xtcpCfg.MinRetryInterval != 90 || xtcpCfg.FallbackTimeoutMs != 1000 {
				t.Fatalf("unexpected completed defaults: %+v", xtcpCfg)
			}
		})
	}
}

func TestServiceConfigManagerStoreXTCPVisitorValidation(t *testing.T) {
	storeSource, err := source.NewStoreSource(source.StoreSourceConfig{
		Path: filepath.Join(t.TempDir(), "store.json"),
	})
	if err != nil {
		t.Fatalf("new store source: %v", err)
	}
	agg := source.NewAggregator(source.NewConfigSource())
	agg.SetStoreSource(storeSource)

	mgr := &serviceConfigManager{
		svr: &Service{
			aggregator:   agg,
			configSource: agg.ConfigSource(),
			storeSource:  storeSource,
			reloadCommon: &v1.ClientCommonConfig{},
		},
	}

	// Zero retry/timeout fields are accepted via Complete() defaults on validation without mutating stored raw fields.
	validCfg := newTestRawXTCPVisitorConfig("xtcp-store")
	validCfg.KeepTunnelOpen = true
	if _, err := mgr.CreateStoreVisitor(validCfg); err != nil {
		t.Fatalf("create valid store visitor: %v", err)
	}
	if len(mgr.svr.visitorCfgs) != 1 {
		t.Fatalf("expected 1 runtime visitor, got %d", len(mgr.svr.visitorCfgs))
	}
	applied := mgr.svr.visitorCfgs[0].(*v1.XTCPVisitorConfig)
	if applied.MaxRetriesAnHour != 8 || applied.MinRetryInterval != 90 || applied.FallbackTimeoutMs != 1000 {
		t.Fatalf("unexpected runtime defaults: %+v", applied)
	}
	rawStored := storeSource.GetVisitor("xtcp-store").(*v1.XTCPVisitorConfig)
	if rawStored.MaxRetriesAnHour != 0 || rawStored.MinRetryInterval != 0 || rawStored.FallbackTimeoutMs != 0 {
		t.Fatalf("runtime defaults should not be persisted in store: %+v", rawStored)
	}

	invalidCases := []struct {
		name    string
		mutate  func(*v1.XTCPVisitorConfig)
		wantErr string
	}{
		{
			name:    "negative minRetryInterval",
			mutate:  func(c *v1.XTCPVisitorConfig) { c.MinRetryInterval = -1 },
			wantErr: "minRetryInterval must be non-negative",
		},
		{
			name:    "negative maxRetriesAnHour",
			mutate:  func(c *v1.XTCPVisitorConfig) { c.MaxRetriesAnHour = -1 },
			wantErr: "maxRetriesAnHour must be non-negative",
		},
		{
			name:    "negative fallbackTimeoutMs",
			mutate:  func(c *v1.XTCPVisitorConfig) { c.FallbackTimeoutMs = -1 },
			wantErr: "fallbackTimeoutMs must be non-negative",
		},
	}
	if strconv.IntSize >= 64 {
		overflowSec := int64(9223372037)
		invalidCases = append(invalidCases, struct {
			name    string
			mutate  func(*v1.XTCPVisitorConfig)
			wantErr string
		}{
			name:    "overflow minRetryInterval",
			mutate:  func(c *v1.XTCPVisitorConfig) { c.MinRetryInterval = int(overflowSec) },
			wantErr: "minRetryInterval must not exceed",
		})
	}

	for _, tc := range invalidCases {
		t.Run("create_"+tc.name, func(t *testing.T) {
			bad := newTestRawXTCPVisitorConfig("xtcp-bad")
			bad.KeepTunnelOpen = true
			tc.mutate(bad)
			_, err := mgr.CreateStoreVisitor(bad)
			if !errors.Is(err, configmgmt.ErrInvalidArgument) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected invalid argument containing %q, got: %v", tc.wantErr, err)
			}
			if storeSource.GetVisitor("xtcp-bad") != nil {
				t.Fatal("invalid visitor should not be persisted in store")
			}
		})

		t.Run("update_"+tc.name, func(t *testing.T) {
			bad := newTestRawXTCPVisitorConfig("xtcp-store")
			bad.KeepTunnelOpen = true
			tc.mutate(bad)
			_, err := mgr.UpdateStoreVisitor("xtcp-store", bad)
			if !errors.Is(err, configmgmt.ErrInvalidArgument) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected invalid argument containing %q, got: %v", tc.wantErr, err)
			}
			unchanged := storeSource.GetVisitor("xtcp-store").(*v1.XTCPVisitorConfig)
			if unchanged.MaxRetriesAnHour != 0 || unchanged.MinRetryInterval != 0 || unchanged.FallbackTimeoutMs != 0 {
				t.Fatalf("invalid update should not overwrite stored visitor: %+v", unchanged)
			}
		})
	}
}

package client

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/fatedier/frp/client/configmgmt"
	"github.com/fatedier/frp/client/proxy"
	"github.com/fatedier/frp/pkg/config"
	"github.com/fatedier/frp/pkg/config/source"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/config/v1/validation"
	"github.com/fatedier/frp/pkg/util/log"
)

type serviceConfigManager struct {
	svr *Service
}

func newServiceConfigManager(svr *Service) configmgmt.ConfigManager {
	return &serviceConfigManager{svr: svr}
}

func (m *serviceConfigManager) ReloadFromFile(strict bool) error {
	if m.svr.configFilePath == "" {
		return fmt.Errorf("%w: frpc has no config file path", configmgmt.ErrInvalidArgument)
	}

	result, err := config.LoadClientConfigResult(m.svr.configFilePath, strict)
	if err != nil {
		return fmt.Errorf("%w: %v", configmgmt.ErrInvalidArgument, err)
	}

	proxyCfgsForValidation, visitorCfgsForValidation := config.FilterClientConfigurers(
		result.Common,
		result.Proxies,
		result.Visitors,
	)
	proxyCfgsForValidation = config.CompleteProxyConfigurers(proxyCfgsForValidation)
	visitorCfgsForValidation = config.CompleteVisitorConfigurers(visitorCfgsForValidation)

	if _, err := validation.ValidateAllClientConfig(result.Common, proxyCfgsForValidation, visitorCfgsForValidation, m.svr.unsafeFeatures); err != nil {
		return fmt.Errorf("%w: %v", configmgmt.ErrInvalidArgument, err)
	}

	var reloadPlugins func()
	err = func() error {
		m.svr.reloadMu.Lock()
		defer m.svr.reloadMu.Unlock()
		if m.svr.stopped {
			return errServiceStopped
		}

		// Snapshot plugins and apply config in the same transaction as control handoff.
		m.svr.ctlMu.RLock()
		ctl := m.svr.ctl
		m.svr.ctlMu.RUnlock()
		if ctl != nil {
			reloadPlugins = ctl.pm.PreparePluginReload()
		}
		return m.svr.updateConfigSourceLocked(result.Common, result.Proxies, result.Visitors)
	}()
	if err != nil {
		return fmt.Errorf("%w: %v", configmgmt.ErrApplyConfig, err)
	}

	// Certificate file I/O must not hold the reload transaction lock.
	if reloadPlugins != nil {
		reloadPlugins()
	}

	log.Infof("success reload conf")
	return nil
}

func (m *serviceConfigManager) ReadConfigFile() (string, error) {
	if m.svr.configFilePath == "" {
		return "", fmt.Errorf("%w: frpc has no config file path", configmgmt.ErrInvalidArgument)
	}

	content, err := os.ReadFile(m.svr.configFilePath)
	if err != nil {
		return "", fmt.Errorf("%w: %v", configmgmt.ErrInvalidArgument, err)
	}
	return string(content), nil
}

func (m *serviceConfigManager) WriteConfigFile(content []byte) error {
	if len(content) == 0 {
		return fmt.Errorf("%w: body can't be empty", configmgmt.ErrInvalidArgument)
	}

	if err := os.WriteFile(m.svr.configFilePath, content, 0o600); err != nil {
		return err
	}
	return nil
}

func (m *serviceConfigManager) GetProxyStatus() []*proxy.WorkingStatus {
	return m.svr.getAllProxyStatus()
}

func (m *serviceConfigManager) GetProxyConfig(name string) (v1.ProxyConfigurer, bool) {
	if ws, ok := m.svr.getProxyStatus(name); ok {
		return ws.Cfg, true
	}
	return proxyStore.lookup(m, name)
}

func (m *serviceConfigManager) GetVisitorConfig(name string) (v1.VisitorConfigurer, bool) {
	if cfg, ok := m.svr.getVisitorCfg(name); ok {
		return cfg, true
	}
	return visitorStore.lookup(m, name)
}

func (m *serviceConfigManager) IsStoreProxyEnabled(name string) bool {
	if name == "" {
		return false
	}

	cfg, ok := proxyStore.lookup(m, name)
	if !ok {
		return false
	}
	enabled := cfg.GetBaseConfig().Enabled
	return enabled == nil || *enabled
}

func (m *serviceConfigManager) StoreEnabled() bool {
	return m.storeSource() != nil
}

func (m *serviceConfigManager) ListStoreProxies() ([]v1.ProxyConfigurer, error) {
	return listStoreEntries(m, (*source.StoreSource).GetAllProxies)
}

func (m *serviceConfigManager) GetStoreProxy(name string) (v1.ProxyConfigurer, error) {
	return proxyStore.getEntry(m, name)
}

func (m *serviceConfigManager) CreateStoreProxy(cfg v1.ProxyConfigurer) (v1.ProxyConfigurer, error) {
	return proxyStore.create(m, cfg, (*source.StoreSource).AddProxy)
}

func (m *serviceConfigManager) UpdateStoreProxy(name string, cfg v1.ProxyConfigurer) (v1.ProxyConfigurer, error) {
	return proxyStore.update(m, name, cfg, (*source.StoreSource).UpdateProxy)
}

func (m *serviceConfigManager) DeleteStoreProxy(name string) error {
	return proxyStore.delete(m, name, (*source.StoreSource).RemoveProxy)
}

func (m *serviceConfigManager) ListStoreVisitors() ([]v1.VisitorConfigurer, error) {
	return listStoreEntries(m, (*source.StoreSource).GetAllVisitors)
}

func (m *serviceConfigManager) GetStoreVisitor(name string) (v1.VisitorConfigurer, error) {
	return visitorStore.getEntry(m, name)
}

func (m *serviceConfigManager) CreateStoreVisitor(cfg v1.VisitorConfigurer) (v1.VisitorConfigurer, error) {
	return visitorStore.create(m, cfg, (*source.StoreSource).AddVisitor)
}

func (m *serviceConfigManager) UpdateStoreVisitor(name string, cfg v1.VisitorConfigurer) (v1.VisitorConfigurer, error) {
	return visitorStore.update(m, name, cfg, (*source.StoreSource).UpdateVisitor)
}

func (m *serviceConfigManager) DeleteStoreVisitor(name string) error {
	return visitorStore.delete(m, name, (*source.StoreSource).RemoveVisitor)
}

func (m *serviceConfigManager) GracefulClose(d time.Duration) {
	m.svr.GracefulClose(d)
}

func (m *serviceConfigManager) storeSource() *source.StoreSource {
	m.svr.reloadMu.Lock()
	storeSource := m.svr.storeSource
	m.svr.reloadMu.Unlock()
	return storeSource
}

func (m *serviceConfigManager) storeSourceOrError() (*source.StoreSource, error) {
	storeSource := m.storeSource()
	if storeSource == nil {
		return nil, fmt.Errorf("%w: store API is disabled", configmgmt.ErrStoreDisabled)
	}
	return storeSource, nil
}

// T is v1.ProxyConfigurer or v1.VisitorConfigurer. Its zero value is a nil interface.
type storeConfigurer[T any] interface {
	comparable
	Clone() T
	Complete()
}

type storeKind[T storeConfigurer[T]] struct {
	kind     string
	name     func(T) string
	validate func(T) error
	get      func(*source.StoreSource, string) T
}

var proxyStore = storeKind[v1.ProxyConfigurer]{
	kind:     "proxy",
	name:     func(cfg v1.ProxyConfigurer) string { return cfg.GetBaseConfig().Name },
	validate: validation.ValidateProxyConfigurerForClient,
	get:      (*source.StoreSource).GetProxy,
}

var visitorStore = storeKind[v1.VisitorConfigurer]{
	kind:     "visitor",
	name:     func(cfg v1.VisitorConfigurer) string { return cfg.GetBaseConfig().Name },
	validate: validation.ValidateVisitorConfigurer,
	get:      (*source.StoreSource).GetVisitor,
}

func (s storeKind[T]) lookup(m *serviceConfigManager, name string) (T, bool) {
	var zero T
	storeSource := m.storeSource()
	if storeSource == nil {
		return zero, false
	}
	cfg := s.get(storeSource, name)
	return cfg, cfg != zero
}

func listStoreEntries[T any](m *serviceConfigManager, list func(*source.StoreSource) ([]T, error)) ([]T, error) {
	storeSource, err := m.storeSourceOrError()
	if err != nil {
		return nil, err
	}
	return list(storeSource)
}

func (s storeKind[T]) getEntry(m *serviceConfigManager, name string) (T, error) {
	var zero T
	if name == "" {
		return zero, fmt.Errorf("%w: %s name is required", configmgmt.ErrInvalidArgument, s.kind)
	}
	storeSource, err := m.storeSourceOrError()
	if err != nil {
		return zero, err
	}

	cfg := s.get(storeSource, name)
	if cfg == zero {
		return zero, fmt.Errorf("%w: %s %q", configmgmt.ErrNotFound, s.kind, name)
	}
	return cfg, nil
}

func (s storeKind[T]) create(m *serviceConfigManager, cfg T, add func(*source.StoreSource, T) error) (T, error) {
	var zero T
	if err := s.validateConfigurer(cfg); err != nil {
		return zero, fmt.Errorf("%w: validation error: %v", configmgmt.ErrInvalidArgument, err)
	}

	name := s.name(cfg)
	persisted, err := s.mutateAndReload(m, name, true, func(storeSource *source.StoreSource) error {
		err := add(storeSource, cfg)
		if errors.Is(err, source.ErrAlreadyExists) {
			return fmt.Errorf("%w: %v", configmgmt.ErrConflict, err)
		}
		return err
	})
	if err != nil {
		return zero, err
	}
	log.Infof("store: created %s %q", s.kind, name)
	return persisted, nil
}

func (s storeKind[T]) update(m *serviceConfigManager, name string, cfg T, update func(*source.StoreSource, T) error) (T, error) {
	var zero T
	if name == "" {
		return zero, fmt.Errorf("%w: %s name is required", configmgmt.ErrInvalidArgument, s.kind)
	}
	if cfg == zero {
		return zero, fmt.Errorf("%w: invalid %s config: type is required", configmgmt.ErrInvalidArgument, s.kind)
	}
	if s.name(cfg) != name {
		return zero, fmt.Errorf("%w: %s name in URL must match name in body", configmgmt.ErrInvalidArgument, s.kind)
	}
	if err := s.validateConfigurer(cfg); err != nil {
		return zero, fmt.Errorf("%w: validation error: %v", configmgmt.ErrInvalidArgument, err)
	}

	persisted, err := s.mutateAndReload(m, name, true, func(storeSource *source.StoreSource) error {
		err := update(storeSource, cfg)
		if errors.Is(err, source.ErrNotFound) {
			return fmt.Errorf("%w: %v", configmgmt.ErrNotFound, err)
		}
		return err
	})
	if err != nil {
		return zero, err
	}
	log.Infof("store: updated %s %q", s.kind, name)
	return persisted, nil
}

func (s storeKind[T]) delete(m *serviceConfigManager, name string, remove func(*source.StoreSource, string) error) error {
	if name == "" {
		return fmt.Errorf("%w: %s name is required", configmgmt.ErrInvalidArgument, s.kind)
	}

	_, err := s.mutateAndReload(m, name, false, func(storeSource *source.StoreSource) error {
		err := remove(storeSource, name)
		if errors.Is(err, source.ErrNotFound) {
			return fmt.Errorf("%w: %v", configmgmt.ErrNotFound, err)
		}
		return err
	})
	if err != nil {
		return err
	}
	log.Infof("store: deleted %s %q", s.kind, name)
	return nil
}

func (s storeKind[T]) mutateAndReload(
	m *serviceConfigManager, name string, readBack bool, mutate func(*source.StoreSource) error,
) (T, error) {
	var zero T
	m.svr.reloadMu.Lock()
	defer m.svr.reloadMu.Unlock()
	if m.svr.stopped {
		return zero, fmt.Errorf("%w: %v", configmgmt.ErrApplyConfig, errServiceStopped)
	}

	storeSource := m.svr.storeSource
	if storeSource == nil {
		return zero, fmt.Errorf("%w: store API is disabled", configmgmt.ErrStoreDisabled)
	}

	if err := mutate(storeSource); err != nil {
		return zero, err
	}
	if err := m.svr.reloadConfigFromSourcesLocked(); err != nil {
		return zero, fmt.Errorf("%w: failed to apply config: %v", configmgmt.ErrApplyConfig, err)
	}
	if !readBack {
		return zero, nil
	}

	persisted := s.get(storeSource, name)
	if persisted == zero {
		return zero, fmt.Errorf("%w: %s %q not found in store after mutation", configmgmt.ErrApplyConfig, s.kind, name)
	}
	return persisted.Clone(), nil
}

func (s storeKind[T]) validateConfigurer(cfg T) error {
	var zero T
	if cfg == zero {
		return fmt.Errorf("invalid %s config", s.kind)
	}
	runtimeCfg := cfg.Clone()
	if runtimeCfg == zero {
		return fmt.Errorf("invalid %s config", s.kind)
	}
	runtimeCfg.Complete()
	return s.validate(runtimeCfg)
}

// Copyright 2025 The frp Authors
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

package http

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/fatedier/frp/client/configmgmt"
	"github.com/fatedier/frp/client/http/model"
	"github.com/fatedier/frp/client/proxy"
	httppkg "github.com/fatedier/frp/pkg/util/http"
	"github.com/fatedier/frp/pkg/util/jsonx"
)

// Controller handles HTTP API requests for frpc.
type Controller struct {
	serverAddr string
	manager    configmgmt.ConfigManager
}

// ControllerParams contains parameters for creating an APIController.
type ControllerParams struct {
	ServerAddr string
	Manager    configmgmt.ConfigManager
}

func NewController(params ControllerParams) *Controller {
	return &Controller{
		serverAddr: params.ServerAddr,
		manager:    params.Manager,
	}
}

func (c *Controller) toHTTPError(err error) error {
	if err == nil {
		return nil
	}

	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, configmgmt.ErrInvalidArgument):
		code = http.StatusBadRequest
	case errors.Is(err, configmgmt.ErrNotFound), errors.Is(err, configmgmt.ErrStoreDisabled):
		code = http.StatusNotFound
	case errors.Is(err, configmgmt.ErrConflict):
		code = http.StatusConflict
	}
	return httppkg.NewError(code, err.Error())
}

// Reload handles GET /api/reload
func (c *Controller) Reload(ctx *httppkg.Context) (any, error) {
	strictConfigMode := false
	strictStr := ctx.Query("strictConfig")
	if strictStr != "" {
		strictConfigMode, _ = strconv.ParseBool(strictStr)
	}

	if err := c.manager.ReloadFromFile(strictConfigMode); err != nil {
		return nil, c.toHTTPError(err)
	}
	return nil, nil
}

// Stop handles POST /api/stop
func (c *Controller) Stop(ctx *httppkg.Context) (any, error) {
	go c.manager.GracefulClose(100 * time.Millisecond)
	return nil, nil
}

// Status handles GET /api/status
func (c *Controller) Status(ctx *httppkg.Context) (any, error) {
	res := make(model.StatusResp)
	ps := c.manager.GetProxyStatus()
	if ps == nil {
		return res, nil
	}

	for _, status := range ps {
		res[status.Type] = append(res[status.Type], c.buildProxyStatusResp(status))
	}

	for _, arrs := range res {
		if len(arrs) <= 1 {
			continue
		}
		slices.SortFunc(arrs, func(a, b model.ProxyStatusResp) int {
			return cmp.Compare(a.Name, b.Name)
		})
	}
	return res, nil
}

// GetConfig handles GET /api/config
func (c *Controller) GetConfig(ctx *httppkg.Context) (any, error) {
	content, err := c.manager.ReadConfigFile()
	if err != nil {
		return nil, c.toHTTPError(err)
	}
	return content, nil
}

// PutConfig handles PUT /api/config
func (c *Controller) PutConfig(ctx *httppkg.Context) (any, error) {
	body, err := ctx.Body()
	if err != nil {
		return nil, httppkg.NewError(http.StatusBadRequest, fmt.Sprintf("read request body error: %v", err))
	}

	if len(body) == 0 {
		return nil, httppkg.NewError(http.StatusBadRequest, "body can't be empty")
	}

	if err := c.manager.WriteConfigFile(body); err != nil {
		return nil, c.toHTTPError(err)
	}
	return nil, nil
}

func (c *Controller) buildProxyStatusResp(status *proxy.WorkingStatus) model.ProxyStatusResp {
	psr := model.ProxyStatusResp{
		Name:   status.Name,
		Type:   status.Type,
		Status: status.Phase,
		Err:    status.Err,
	}
	baseCfg := status.Cfg.GetBaseConfig()
	if baseCfg.LocalPort != 0 {
		psr.LocalAddr = net.JoinHostPort(baseCfg.LocalIP, strconv.Itoa(baseCfg.LocalPort))
	}
	psr.Plugin = baseCfg.Plugin.Type

	if status.Err == "" || status.Phase == proxy.ProxyPhaseRunning {
		psr.RemoteAddr = status.RemoteAddr
		if slices.Contains([]string{"tcp", "udp"}, status.Type) {
			// frps reports only the port, as ":6000". It is empty until the proxy has started.
			if _, port, err := net.SplitHostPort(status.RemoteAddr); err == nil {
				psr.RemoteAddr = net.JoinHostPort(c.serverAddr, port)
			} else {
				psr.RemoteAddr = c.serverAddr + status.RemoteAddr
			}
		}
	}

	if c.manager.IsStoreProxyEnabled(status.Name) {
		psr.Source = model.SourceStore
	}
	return psr
}

// GetProxyConfig handles GET /api/proxy/{name}/config
func (c *Controller) GetProxyConfig(ctx *httppkg.Context) (any, error) {
	return getConfig(c, ctx, "proxy", configmgmt.ConfigManager.GetProxyConfig, model.ProxyDefinitionFromConfigurer)
}

// GetVisitorConfig handles GET /api/visitor/{name}/config
func (c *Controller) GetVisitorConfig(ctx *httppkg.Context) (any, error) {
	return getConfig(c, ctx, "visitor", configmgmt.ConfigManager.GetVisitorConfig, model.VisitorDefinitionFromConfigurer)
}

func (c *Controller) ListStoreProxies(ctx *httppkg.Context) (any, error) {
	proxies, err := listStoreDefinitions(c, configmgmt.ConfigManager.ListStoreProxies, model.ProxyDefinitionFromConfigurer,
		func(p model.ProxyDefinition) string { return p.Name })
	if err != nil {
		return nil, err
	}
	return model.ProxyListResp{Proxies: proxies}, nil
}

func (c *Controller) GetStoreProxy(ctx *httppkg.Context) (any, error) {
	return getStoreEntry(c, ctx, "proxy", configmgmt.ConfigManager.GetStoreProxy, model.ProxyDefinitionFromConfigurer)
}

func (c *Controller) CreateStoreProxy(ctx *httppkg.Context) (any, error) {
	return createStoreEntry(c, ctx, &model.ProxyDefinition{},
		configmgmt.ConfigManager.CreateStoreProxy, model.ProxyDefinitionFromConfigurer)
}

func (c *Controller) UpdateStoreProxy(ctx *httppkg.Context) (any, error) {
	return updateStoreEntry(c, ctx, "proxy", &model.ProxyDefinition{},
		configmgmt.ConfigManager.UpdateStoreProxy, model.ProxyDefinitionFromConfigurer)
}

func (c *Controller) DeleteStoreProxy(ctx *httppkg.Context) (any, error) {
	return c.deleteStoreEntry(ctx, "proxy", configmgmt.ConfigManager.DeleteStoreProxy)
}

func (c *Controller) ListStoreVisitors(ctx *httppkg.Context) (any, error) {
	visitors, err := listStoreDefinitions(c, configmgmt.ConfigManager.ListStoreVisitors, model.VisitorDefinitionFromConfigurer,
		func(v model.VisitorDefinition) string { return v.Name })
	if err != nil {
		return nil, err
	}
	return model.VisitorListResp{Visitors: visitors}, nil
}

func (c *Controller) GetStoreVisitor(ctx *httppkg.Context) (any, error) {
	return getStoreEntry(c, ctx, "visitor", configmgmt.ConfigManager.GetStoreVisitor, model.VisitorDefinitionFromConfigurer)
}

func (c *Controller) CreateStoreVisitor(ctx *httppkg.Context) (any, error) {
	return createStoreEntry(c, ctx, &model.VisitorDefinition{},
		configmgmt.ConfigManager.CreateStoreVisitor, model.VisitorDefinitionFromConfigurer)
}

func (c *Controller) UpdateStoreVisitor(ctx *httppkg.Context) (any, error) {
	return updateStoreEntry(c, ctx, "visitor", &model.VisitorDefinition{},
		configmgmt.ConfigManager.UpdateStoreVisitor, model.VisitorDefinitionFromConfigurer)
}

func (c *Controller) DeleteStoreVisitor(ctx *httppkg.Context) (any, error) {
	return c.deleteStoreEntry(ctx, "visitor", configmgmt.ConfigManager.DeleteStoreVisitor)
}

func requiredConfigName(ctx *httppkg.Context, kind string) (string, error) {
	name := ctx.Param("name")
	if name == "" {
		return "", httppkg.NewError(http.StatusBadRequest, kind+" name is required")
	}
	return name, nil
}

func configResponse[T, D any](c *Controller, cfg T, err error, convert func(T) (D, error)) (any, error) {
	if err != nil {
		return nil, c.toHTTPError(err)
	}
	payload, err := convert(cfg)
	if err != nil {
		return nil, httppkg.NewError(http.StatusInternalServerError, err.Error())
	}
	return payload, nil
}

func getConfig[T, D any](
	c *Controller, ctx *httppkg.Context, kind string,
	get func(configmgmt.ConfigManager, string) (T, bool), convert func(T) (D, error),
) (any, error) {
	name, err := requiredConfigName(ctx, kind)
	if err != nil {
		return nil, err
	}
	cfg, ok := get(c.manager, name)
	if !ok {
		return nil, httppkg.NewError(http.StatusNotFound, fmt.Sprintf("%s %q not found", kind, name))
	}
	return configResponse(c, cfg, nil, convert)
}

func listStoreDefinitions[T, D any](
	c *Controller, list func(configmgmt.ConfigManager) ([]T, error),
	convert func(T) (D, error), name func(D) string,
) ([]D, error) {
	configs, err := list(c.manager)
	if err != nil {
		return nil, c.toHTTPError(err)
	}

	definitions := make([]D, 0, len(configs))
	for _, cfg := range configs {
		payload, err := convert(cfg)
		if err != nil {
			return nil, httppkg.NewError(http.StatusInternalServerError, err.Error())
		}
		definitions = append(definitions, payload)
	}
	slices.SortFunc(definitions, func(a, b D) int {
		return cmp.Compare(name(a), name(b))
	})
	return definitions, nil
}

func getStoreEntry[T, D any](
	c *Controller, ctx *httppkg.Context, kind string,
	get func(configmgmt.ConfigManager, string) (T, error), convert func(T) (D, error),
) (any, error) {
	name, err := requiredConfigName(ctx, kind)
	if err != nil {
		return nil, err
	}
	cfg, err := get(c.manager, name)
	return configResponse(c, cfg, err, convert)
}

type storeDefinition[T any] interface {
	Validate(pathName string, isUpdate bool) error
	ToConfigurer() (T, error)
}

func readStoreConfig[T any](ctx *httppkg.Context, payload storeDefinition[T], name string, isUpdate bool) (T, error) {
	var zero T
	body, err := ctx.Body()
	if err != nil {
		return zero, httppkg.NewError(http.StatusBadRequest, fmt.Sprintf("read body error: %v", err))
	}
	if err := jsonx.Unmarshal(body, payload); err != nil {
		return zero, httppkg.NewError(http.StatusBadRequest, fmt.Sprintf("parse JSON error: %v", err))
	}
	if err := payload.Validate(name, isUpdate); err != nil {
		return zero, httppkg.NewError(http.StatusBadRequest, err.Error())
	}
	cfg, err := payload.ToConfigurer()
	if err != nil {
		return zero, httppkg.NewError(http.StatusBadRequest, err.Error())
	}
	return cfg, nil
}

func createStoreEntry[T, D any](
	c *Controller, ctx *httppkg.Context, payload storeDefinition[T],
	create func(configmgmt.ConfigManager, T) (T, error), convert func(T) (D, error),
) (any, error) {
	cfg, err := readStoreConfig(ctx, payload, "", false)
	if err != nil {
		return nil, err
	}
	created, err := create(c.manager, cfg)
	return configResponse(c, created, err, convert)
}

func updateStoreEntry[T, D any](
	c *Controller, ctx *httppkg.Context, kind string, payload storeDefinition[T],
	update func(configmgmt.ConfigManager, string, T) (T, error), convert func(T) (D, error),
) (any, error) {
	name, err := requiredConfigName(ctx, kind)
	if err != nil {
		return nil, err
	}
	cfg, err := readStoreConfig(ctx, payload, name, true)
	if err != nil {
		return nil, err
	}
	updated, err := update(c.manager, name, cfg)
	return configResponse(c, updated, err, convert)
}

func (c *Controller) deleteStoreEntry(
	ctx *httppkg.Context, kind string, remove func(configmgmt.ConfigManager, string) error,
) (any, error) {
	name, err := requiredConfigName(ctx, kind)
	if err != nil {
		return nil, err
	}
	if err := remove(c.manager, name); err != nil {
		return nil, c.toHTTPError(err)
	}
	return nil, nil
}

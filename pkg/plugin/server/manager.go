// Copyright 2019 fatedier, fatedier@gmail.com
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

package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/pkg/util/xlog"
)

type Manager struct {
	loginPlugins       []Plugin
	newProxyPlugins    []Plugin
	closeProxyPlugins  []Plugin
	pingPlugins        []Plugin
	newWorkConnPlugins []Plugin
	newUserConnPlugins []Plugin
}

func NewManager() *Manager {
	return &Manager{
		loginPlugins:       make([]Plugin, 0),
		newProxyPlugins:    make([]Plugin, 0),
		closeProxyPlugins:  make([]Plugin, 0),
		pingPlugins:        make([]Plugin, 0),
		newWorkConnPlugins: make([]Plugin, 0),
		newUserConnPlugins: make([]Plugin, 0),
	}
}

func newPluginRequestContext(ctx context.Context) (context.Context, *xlog.Logger) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqid, _ := util.RandID()
	xl := xlog.FromContextSafe(ctx).Spawn().AppendPrefix("reqid: " + reqid)
	ctx = xlog.NewContext(ctx, xl)
	return NewReqidContext(ctx, reqid), xl
}

type pluginErrorLogMode bool

const (
	// Warn is the zero value because it is the default for mutable plugin operations.
	pluginErrorLogWarn pluginErrorLogMode = false
	pluginErrorLogInfo pluginErrorLogMode = true
)

func logPluginError(xl *xlog.Logger, p Plugin, op string, err error, mode pluginErrorLogMode) {
	if mode == pluginErrorLogInfo {
		xl.Infof("send %s request to plugin [%s] error: %v", op, p.Name(), err)
		return
	}
	xl.Warnf("send %s request to plugin [%s] error: %v", op, p.Name(), err)
}

func handleMutableContent[T any](
	ctx context.Context,
	plugins []Plugin,
	op string,
	content *T,
	logMode pluginErrorLogMode,
) (*T, error) {
	if len(plugins) == 0 {
		return content, nil
	}

	ctx, xl := newPluginRequestContext(ctx)
	for _, p := range plugins {
		res, retContent, err := p.Handle(ctx, op, *content)
		if err == nil && res == nil {
			err = errors.New("plugin returned a nil response")
		}
		if err != nil {
			logPluginError(xl, p, op, err, logMode)
			return nil, errors.New("send " + op + " request to plugin error")
		}
		if res.Reject {
			return nil, fmt.Errorf("%s", res.RejectReason)
		}
		if !res.Unchange {
			next, ok := retContent.(*T)
			if !ok || next == nil {
				if ok {
					err = fmt.Errorf("invalid changed content: got nil %T", next)
				} else {
					err = fmt.Errorf("invalid changed content: expected %T, got %T", content, retContent)
				}
				logPluginError(xl, p, op, err, logMode)
				return nil, errors.New("send " + op + " request to plugin error")
			}
			content = next
		}
	}
	return content, nil
}

func (m *Manager) Register(p Plugin) {
	if p.IsSupport(OpLogin) {
		m.loginPlugins = append(m.loginPlugins, p)
	}
	if p.IsSupport(OpNewProxy) {
		m.newProxyPlugins = append(m.newProxyPlugins, p)
	}
	if p.IsSupport(OpCloseProxy) {
		m.closeProxyPlugins = append(m.closeProxyPlugins, p)
	}
	if p.IsSupport(OpPing) {
		m.pingPlugins = append(m.pingPlugins, p)
	}
	if p.IsSupport(OpNewWorkConn) {
		m.newWorkConnPlugins = append(m.newWorkConnPlugins, p)
	}
	if p.IsSupport(OpNewUserConn) {
		m.newUserConnPlugins = append(m.newUserConnPlugins, p)
	}
}

func (m *Manager) Login(ctx context.Context, content *LoginContent) (*LoginContent, error) {
	return handleMutableContent(ctx, m.loginPlugins, OpLogin, content, pluginErrorLogWarn)
}

func (m *Manager) NewProxy(ctx context.Context, content *NewProxyContent) (*NewProxyContent, error) {
	return handleMutableContent(ctx, m.newProxyPlugins, OpNewProxy, content, pluginErrorLogWarn)
}

func (m *Manager) CloseProxy(ctx context.Context, content *CloseProxyContent) error {
	if len(m.closeProxyPlugins) == 0 {
		return nil
	}

	errs := make([]string, 0)
	ctx, xl := newPluginRequestContext(ctx)

	for _, p := range m.closeProxyPlugins {
		_, _, err := p.Handle(ctx, OpCloseProxy, *content)
		if err != nil {
			xl.Warnf("send CloseProxy request to plugin [%s] error: %v", p.Name(), err)
			errs = append(errs, fmt.Sprintf("[%s]: %v", p.Name(), err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("send CloseProxy request to plugin errors: %s", strings.Join(errs, "; "))
	}
	return nil
}

func (m *Manager) Ping(ctx context.Context, content *PingContent) (*PingContent, error) {
	return handleMutableContent(ctx, m.pingPlugins, OpPing, content, pluginErrorLogWarn)
}

func (m *Manager) NewWorkConn(ctx context.Context, content *NewWorkConnContent) (*NewWorkConnContent, error) {
	return handleMutableContent(ctx, m.newWorkConnPlugins, OpNewWorkConn, content, pluginErrorLogWarn)
}

func (m *Manager) NewUserConn(ctx context.Context, content *NewUserConnContent) (*NewUserConnContent, error) {
	// Preserve the pre-refactor log level for NewUserConn plugin errors.
	return handleMutableContent(ctx, m.newUserConnPlugins, OpNewUserConn, content, pluginErrorLogInfo)
}

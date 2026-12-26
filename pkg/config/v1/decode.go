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

package v1

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/fatedier/frp/pkg/util/jsonx"
)

type DecodeOptions struct {
	DisallowUnknownFields bool
}

func decodeJSONWithOptions(b []byte, out any, options DecodeOptions) error {
	return jsonx.UnmarshalWithOptions(b, out, jsonx.DecodeOptions{
		RejectUnknownMembers: options.DisallowUnknownFields,
	})
}

func isJSONNull(b []byte) bool {
	return len(b) == 0 || string(b) == "null"
}

type typedEnvelope struct {
	Type   string           `json:"type"`
	Plugin jsonx.RawMessage `json:"plugin,omitempty"`
}

func DecodeProxyConfigurerJSON(b []byte, options DecodeOptions) (ProxyConfigurer, error) {
	return decodeConfigurerJSON(b, options, "proxy", "ProxyConfig",
		NewProxyConfigurerByType, DecodeClientPluginOptionsJSON,
		func(c ProxyConfigurer, p TypedClientPluginOptions) { c.GetBaseConfig().Plugin = p })
}

func DecodeVisitorConfigurerJSON(b []byte, options DecodeOptions) (VisitorConfigurer, error) {
	return decodeConfigurerJSON(b, options, "visitor", "VisitorConfig",
		NewVisitorConfigurerByType, DecodeVisitorPluginOptionsJSON,
		func(c VisitorConfigurer, p TypedVisitorPluginOptions) { c.GetBaseConfig().Plugin = p })
}

func decodeConfigurerJSON[K ~string, C comparable, P any](
	b []byte, options DecodeOptions, kind, configName string,
	newConfigurer func(K) C,
	decodePlugin func([]byte, DecodeOptions) (P, error),
	setPlugin func(C, P),
) (C, error) {
	var zero C
	if isJSONNull(b) {
		return zero, errors.New("type is required")
	}

	var env typedEnvelope
	if err := jsonx.Unmarshal(b, &env); err != nil {
		return zero, err
	}

	configurer := newConfigurer(K(env.Type))
	if configurer == zero {
		return zero, fmt.Errorf("unknown %s type: %s", kind, env.Type)
	}
	if err := decodeJSONWithOptions(b, configurer, options); err != nil {
		return zero, fmt.Errorf("unmarshal %s error: %v", configName, err)
	}

	if !isJSONNull(env.Plugin) {
		plugin, err := decodePlugin(env.Plugin, options)
		if err != nil {
			return zero, fmt.Errorf("unmarshal %s plugin error: %v", kind, err)
		}
		setPlugin(configurer, plugin)
	}
	return configurer, nil
}

func DecodeClientPluginOptionsJSON(b []byte, options DecodeOptions) (TypedClientPluginOptions, error) {
	typ, plugin, err := decodePluginOptionsJSON[ClientPluginOptions](
		b, options, "plugin", "ClientPluginOptions", clientPluginOptionsTypeMap)
	return TypedClientPluginOptions{Type: typ, ClientPluginOptions: plugin}, err
}

func DecodeVisitorPluginOptionsJSON(b []byte, options DecodeOptions) (TypedVisitorPluginOptions, error) {
	typ, plugin, err := decodePluginOptionsJSON[VisitorPluginOptions](
		b, options, "visitor plugin", "VisitorPluginOptions", visitorPluginOptionsTypeMap)
	return TypedVisitorPluginOptions{Type: typ, VisitorPluginOptions: plugin}, err
}

func decodePluginOptionsJSON[T any](
	b []byte, options DecodeOptions, kind, optionsName string, types map[string]reflect.Type,
) (string, T, error) {
	var zero T
	if isJSONNull(b) {
		return "", zero, nil
	}

	var env typedEnvelope
	if err := jsonx.Unmarshal(b, &env); err != nil {
		return "", zero, err
	}
	if env.Type == "" {
		return "", zero, fmt.Errorf("%s type is empty", kind)
	}

	v, ok := types[env.Type]
	if !ok {
		return "", zero, fmt.Errorf("unknown %s type: %s", kind, env.Type)
	}
	plugin := reflect.New(v).Interface().(T)
	if err := decodeJSONWithOptions(b, plugin, options); err != nil {
		return "", zero, fmt.Errorf("unmarshal %s error: %v", optionsName, err)
	}
	return env.Type, plugin, nil
}

func DecodeClientConfigJSON(b []byte, options DecodeOptions) (ClientConfig, error) {
	type rawClientConfig struct {
		ClientCommonConfig
		Proxies  []jsonx.RawMessage `json:"proxies,omitempty"`
		Visitors []jsonx.RawMessage `json:"visitors,omitempty"`
	}

	raw := rawClientConfig{}
	if err := decodeJSONWithOptions(b, &raw, options); err != nil {
		return ClientConfig{}, err
	}

	cfg := ClientConfig{ClientCommonConfig: raw.ClientCommonConfig}
	var err error
	cfg.Proxies, err = decodeConfigurers(raw.Proxies, options, "proxy", DecodeProxyConfigurerJSON,
		func(c ProxyConfigurer) TypedProxyConfig {
			return TypedProxyConfig{Type: c.GetBaseConfig().Type, ProxyConfigurer: c}
		})
	if err != nil {
		return ClientConfig{}, err
	}
	cfg.Visitors, err = decodeConfigurers(raw.Visitors, options, "visitor", DecodeVisitorConfigurerJSON,
		func(c VisitorConfigurer) TypedVisitorConfig {
			return TypedVisitorConfig{Type: c.GetBaseConfig().Type, VisitorConfigurer: c}
		})
	if err != nil {
		return ClientConfig{}, err
	}
	return cfg, nil
}

func decodeConfigurers[C, T any](
	items []jsonx.RawMessage, options DecodeOptions, kind string,
	decode func([]byte, DecodeOptions) (C, error), wrap func(C) T,
) ([]T, error) {
	configs := make([]T, len(items))
	for i, data := range items {
		c, err := decode(data, options)
		if err != nil {
			return nil, fmt.Errorf("decode %s at index %d: %w", kind, i, err)
		}
		configs[i] = wrap(c)
	}
	return configs, nil
}

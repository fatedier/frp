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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeJSONNull(t *testing.T) {
	for _, data := range [][]byte{nil, []byte("null")} {
		proxy, err := DecodeProxyConfigurerJSON(data, DecodeOptions{})
		require.EqualError(t, err, "type is required")
		require.Nil(t, proxy)
		visitor, err := DecodeVisitorConfigurerJSON(data, DecodeOptions{})
		require.EqualError(t, err, "type is required")
		require.Nil(t, visitor)

		clientPlugin, err := DecodeClientPluginOptionsJSON(data, DecodeOptions{})
		require.NoError(t, err)
		require.Equal(t, TypedClientPluginOptions{}, clientPlugin)
		visitorPlugin, err := DecodeVisitorPluginOptionsJSON(data, DecodeOptions{})
		require.NoError(t, err)
		require.Equal(t, TypedVisitorPluginOptions{}, visitorPlugin)
	}
}

func TestDecodeClientConfigJSON_EmptyLists(t *testing.T) {
	for _, data := range []string{`{}`, `{"proxies":null,"visitors":null}`, `{"proxies":[],"visitors":[]}`} {
		cfg, err := DecodeClientConfigJSON([]byte(data), DecodeOptions{})
		require.NoError(t, err)
		require.Equal(t, []TypedProxyConfig{}, cfg.Proxies)
		require.Equal(t, []TypedVisitorConfig{}, cfg.Visitors)
	}
}

func TestDecodeClientConfigJSON_TypeErrors(t *testing.T) {
	for _, tc := range []struct{ data, want string }{
		{`{"proxies":[null],"visitors":[null]}`, "decode proxy at index 0: type is required"},
		{`{"proxies":[{"type":"tcp"},{"type":"bad"}]}`, "decode proxy at index 1: unknown proxy type: bad"},
		{`{"visitors":[{"type":"stcp"},{"type":"bad"}]}`, "decode visitor at index 1: unknown visitor type: bad"},
	} {
		cfg, err := DecodeClientConfigJSON([]byte(tc.data), DecodeOptions{})
		require.EqualError(t, err, tc.want)
		require.Zero(t, cfg)
	}
}

func TestDecodePluginOptionsJSON_TypeErrors(t *testing.T) {
	for _, tc := range []struct{ data, clientErr, visitorErr string }{
		{`{}`, "plugin type is empty", "visitor plugin type is empty"},
		{`{"type":"bad"}`, "unknown plugin type: bad", "unknown visitor plugin type: bad"},
	} {
		client, err := DecodeClientPluginOptionsJSON([]byte(tc.data), DecodeOptions{})
		require.EqualError(t, err, tc.clientErr)
		require.Zero(t, client)
		visitor, err := DecodeVisitorPluginOptionsJSON([]byte(tc.data), DecodeOptions{})
		require.EqualError(t, err, tc.visitorErr)
		require.Zero(t, visitor)
	}
}

func TestDecodeProxyConfigurerJSON_StrictPluginUnknownFields(t *testing.T) {
	require := require.New(t)

	data := []byte(`{
		"name":"p1",
		"type":"tcp",
		"localPort":10080,
		"plugin":{
			"type":"http2https",
			"localAddr":"127.0.0.1:8080",
			"unknownInPlugin":"value"
		}
	}`)

	cfg, err := DecodeProxyConfigurerJSON(data, DecodeOptions{DisallowUnknownFields: false})
	require.NoError(err)
	require.IsType(&HTTP2HTTPSPluginOptions{}, cfg.GetBaseConfig().Plugin.ClientPluginOptions)

	_, err = DecodeProxyConfigurerJSON(data, DecodeOptions{DisallowUnknownFields: true})
	require.ErrorContains(err, "unmarshal proxy plugin error: unmarshal ClientPluginOptions error:")
	require.ErrorContains(err, "unknownInPlugin")
}

func TestDecodeVisitorConfigurerJSON_StrictPluginUnknownFields(t *testing.T) {
	require := require.New(t)

	data := []byte(`{
		"name":"v1",
		"type":"stcp",
		"serverName":"server",
		"bindPort":10081,
		"plugin":{
			"type":"virtual_net",
			"destinationIP":"10.0.0.1",
			"unknownInPlugin":"value"
		}
	}`)

	cfg, err := DecodeVisitorConfigurerJSON(data, DecodeOptions{DisallowUnknownFields: false})
	require.NoError(err)
	require.IsType(&VirtualNetVisitorPluginOptions{}, cfg.GetBaseConfig().Plugin.VisitorPluginOptions)

	_, err = DecodeVisitorConfigurerJSON(data, DecodeOptions{DisallowUnknownFields: true})
	require.ErrorContains(err, "unmarshal visitor plugin error: unmarshal VisitorPluginOptions error:")
	require.ErrorContains(err, "unknownInPlugin")
}

func TestDecodeClientConfigJSON_StrictUnknownProxyField(t *testing.T) {
	require := require.New(t)

	data := []byte(`{
		"serverPort":7000,
		"proxies":[
			{
				"name":"p1",
				"type":"tcp",
				"localPort":10080,
				"unknownField":"value"
			}
		]
	}`)

	_, err := DecodeClientConfigJSON(data, DecodeOptions{DisallowUnknownFields: false})
	require.NoError(err)

	_, err = DecodeClientConfigJSON(data, DecodeOptions{DisallowUnknownFields: true})
	require.ErrorContains(err, "unknownField")
}

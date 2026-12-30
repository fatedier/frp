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

package client

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type customTransport struct{}

func (customTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected request through the custom transport")
}

func TestSetTLSConfig(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	checkHTTPS := func(t *testing.T) *http.Transport {
		t.Helper()
		c := New(addr.IP.String(), addr.Port)
		cfg := &tls.Config{RootCAs: roots}
		c.SetTLSConfig(cfg)

		got, err := c.GetConfig(t.Context())
		require.NoError(t, err)
		require.Equal(t, "ok", got)
		tr := c.httpClient.Transport.(*http.Transport)
		require.NotSame(t, cfg, tr.TLSClientConfig)
		require.Nil(t, cfg.NextProtos)
		return tr
	}

	t.Run("default transport", func(t *testing.T) {
		base, ok := http.DefaultTransport.(*http.Transport)
		require.True(t, ok)
		// Clone may initialize HTTP/2 settings on the original transport.
		before := base.Clone()

		tr := checkHTTPS(t)
		require.NotSame(t, base, tr)
		require.Equal(t, before.IdleConnTimeout, tr.IdleConnTimeout)
		require.Same(t, base, http.DefaultTransport)
		require.Equal(t, before.TLSClientConfig, base.TLSClientConfig)
	})

	for _, tc := range []struct {
		name      string
		transport http.RoundTripper
	}{
		{"custom transport", customTransport{}},
		{"nil transport", nil},
		{"typed nil transport", (*http.Transport)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = tc.transport

			checkHTTPS(t)
		})
	}
}

func TestSetTLSConfigNil(t *testing.T) {
	c := New("localhost", 443)
	c.SetTLSConfig(&tls.Config{ServerName: "example.com"})
	c.SetTLSConfig(nil)

	require.Equal(t, "https", c.scheme)
	require.Nil(t, c.httpClient.Transport.(*http.Transport).TLSClientConfig)
}

package auth

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func SetOIDCRequestTimeoutForTest(t *testing.T, timeout time.Duration) {
	t.Helper()
	original := oidcRequestTimeout
	oidcRequestTimeout = timeout
	t.Cleanup(func() { oidcRequestTimeout = original })
}

func TestOidcAuthProviderHTTPClient(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	for _, tc := range []struct {
		name   string
		custom bool
	}{
		{"default", false},
		{"custom TLS without proxy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			provider, err := NewOidcAuthSetter(nil, v1.AuthOIDCClientConfig{
				ClientID:           "test-client",
				TokenEndpointURL:   server.URL,
				InsecureSkipVerify: tc.custom,
			})
			r.NoError(err)
			ctx := provider.tokenSource.(*oidcTokenSource).fallbackCtx
			_, hasDeadline := ctx.Deadline()
			r.False(hasDeadline)
			client, _ := ctx.Value(oauth2.HTTPClient).(*http.Client)
			r.NotNil(client)
			r.Equal(10*time.Second, client.Timeout)
			transport := client.Transport.(*http.Transport)
			r.NotSame(http.DefaultTransport, transport)
			if tc.custom {
				r.Nil(transport.Proxy)
			} else {
				r.Equal(reflect.ValueOf(http.ProxyFromEnvironment).Pointer(), reflect.ValueOf(transport.Proxy).Pointer())
			}
		})
	}
}

package auth_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/fatedier/frp/pkg/auth"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
)

type mockTokenVerifier struct {
	recordContext func(context.Context)
}

func (m *mockTokenVerifier) Verify(ctx context.Context, subject string) (*oidc.IDToken, error) {
	if m.recordContext != nil {
		m.recordContext(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &oidc.IDToken{Subject: subject}, nil
}

func TestOidcAuthConsumerVerifyDeadlines(t *testing.T) {
	r := require.New(t)
	var contexts []context.Context
	verifier := &mockTokenVerifier{recordContext: func(ctx context.Context) {
		contexts = append(contexts, ctx)
	}}
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats, v1.AuthScopeNewWorkConns}, verifier)
	session, err := consumer.VerifyLogin(t.Context(), &msg.Login{PrivilegeKey: "subject"})
	r.NoError(err)
	r.NoError(session.VerifyPing(t.Context(), &msg.Ping{PrivilegeKey: "subject"}))
	r.NoError(session.VerifyNewWorkConn(t.Context(), &msg.NewWorkConn{PrivilegeKey: "subject"}))

	r.Len(contexts, 3)
	for _, ctx := range contexts {
		_, ok := ctx.Deadline()
		r.True(ok)
		r.ErrorIs(ctx.Err(), context.Canceled)
	}
}

func stallOIDCRequest(t *testing.T, req *http.Request) {
	// Drain POST bodies so the server can detect the client disconnecting.
	_, _ = io.Copy(io.Discard, req.Body)
	select {
	case <-req.Context().Done():
	case <-time.After(3 * time.Second):
		t.Errorf("request to %s was not canceled", req.URL.Path)
	}
}

func TestNewTokenVerifierDiscoveryTimeout(t *testing.T) {
	auth.SetOIDCRequestTimeoutForTest(t, 150*time.Millisecond)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		stallOIDCRequest(t, req)
	}))
	defer server.Close()

	// NewTokenVerifier panics on discovery errors.
	defer func() {
		err, _ := recover().(error)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}()
	auth.NewTokenVerifier(v1.AuthOIDCServerConfig{Issuer: server.URL})
}

func TestTokenVerifierRecoversAfterJWKSTimeout(t *testing.T) {
	r := require.New(t)
	auth.SetOIDCRequestTimeoutForTest(t, 500*time.Millisecond)
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	r.NoError(err)
	encode := base64.RawURLEncoding.EncodeToString
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                server.URL,
			"jwks_uri":                              server.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"EdDSA"},
		})
	})
	var requests atomic.Int32
	firstCanceled := make(chan struct{})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, req *http.Request) {
		if requests.Add(1) == 1 {
			stallOIDCRequest(t, req)
			close(firstCanceled)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{"kty": "OKP", "crv": "Ed25519", "x": encode(publicKey)}},
		})
	})

	claims, err := json.Marshal(map[string]any{
		"iss": server.URL, "sub": "test-subject", "exp": time.Now().Add(time.Hour).Unix(),
	})
	r.NoError(err)
	payload := encode([]byte(`{"alg":"EdDSA"}`)) + "." + encode(claims)
	token := payload + "." + encode(ed25519.Sign(privateKey, []byte(payload)))
	verifier := auth.NewTokenVerifier(v1.AuthOIDCServerConfig{Issuer: server.URL})

	// Verify stops waiting before the shared background JWKS request times out.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = verifier.Verify(ctx, token)
	r.ErrorContains(err, context.DeadlineExceeded.Error())
	r.ErrorIs(ctx.Err(), context.DeadlineExceeded)
	select {
	case <-firstCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("background JWKS request did not time out")
	}

	// The server may observe cancellation just before go-oidc clears its in-flight request.
	r.Eventually(func() bool {
		verified, err := verifier.Verify(t.Context(), token)
		return err == nil && verified.Subject == "test-subject"
	}, 2*time.Second, 10*time.Millisecond)
	r.Equal(int32(2), requests.Load())
}

func TestPingWithEmptySubjectFromLoginFails(t *testing.T) {
	r := require.New(t)
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats}, &mockTokenVerifier{})
	session, err := consumer.VerifyLogin(t.Context(), &msg.Login{})
	r.NoError(err)
	err = session.VerifyPing(t.Context(), &msg.Ping{PrivilegeKey: "nonempty"})
	r.EqualError(err, "received different OIDC subject in login and ping. new subject: nonempty")
}

func TestPingAfterLoginWithNewSubjectSucceeds(t *testing.T) {
	r := require.New(t)
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats}, &mockTokenVerifier{})
	session, err := consumer.VerifyLogin(t.Context(), &msg.Login{PrivilegeKey: "ping-after-login"})
	r.NoError(err)
	r.NoError(session.VerifyPing(t.Context(), &msg.Ping{PrivilegeKey: "ping-after-login"}))
	r.NoError(session.VerifyNewWorkConn(t.Context(), &msg.NewWorkConn{}))
}

func TestPingAfterLoginWithDifferentSubjectFails(t *testing.T) {
	r := require.New(t)
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats}, &mockTokenVerifier{})
	session, err := consumer.VerifyLogin(t.Context(), &msg.Login{PrivilegeKey: "sub-a"})
	r.NoError(err)
	err = session.VerifyPing(t.Context(), &msg.Ping{PrivilegeKey: "sub-b"})
	r.EqualError(err, "received different OIDC subject in login and ping. new subject: sub-b")
}

func TestOidcAuthConsumerIsolatesSessions(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats, v1.AuthScopeNewWorkConns}, &mockTokenVerifier{})
	a, err := consumer.VerifyLogin(ctx, &msg.Login{PrivilegeKey: "sub-a"})
	r.NoError(err)
	b, err := consumer.VerifyLogin(ctx, &msg.Login{PrivilegeKey: "sub-b"})
	r.NoError(err)

	checkSession := func(session auth.SessionVerifier, own, other string) {
		t.Helper()
		r.NoError(session.VerifyPing(ctx, &msg.Ping{PrivilegeKey: own}))
		r.NoError(session.VerifyNewWorkConn(ctx, &msg.NewWorkConn{PrivilegeKey: own}))
		r.ErrorContains(session.VerifyPing(ctx, &msg.Ping{PrivilegeKey: other}), "different OIDC subject")
		r.ErrorContains(session.VerifyNewWorkConn(ctx, &msg.NewWorkConn{PrivilegeKey: other}), "different OIDC subject")
	}
	checkSession(a, "sub-a", "sub-b")
	checkSession(b, "sub-b", "sub-a")
}

func TestOidcAuthConsumerConcurrentSessionsWithSameSubject(t *testing.T) {
	ctx := t.Context()
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats, v1.AuthScopeNewWorkConns}, &mockTokenVerifier{})
	var group errgroup.Group
	for range 16 {
		session, err := consumer.VerifyLogin(ctx, &msg.Login{PrivilegeKey: "shared"})
		require.NoError(t, err)
		group.Go(func() error {
			return session.VerifyPing(ctx, &msg.Ping{PrivilegeKey: "shared"})
		})
		group.Go(func() error {
			return session.VerifyNewWorkConn(ctx, &msg.NewWorkConn{PrivilegeKey: "shared"})
		})
	}
	require.NoError(t, group.Wait())
}

func TestOidcAuthConsumerNewWorkConnsOnly(t *testing.T) {
	r := require.New(t)
	calls := 0
	verifier := &mockTokenVerifier{recordContext: func(context.Context) { calls++ }}
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeNewWorkConns}, verifier)
	session, err := consumer.VerifyLogin(t.Context(), &msg.Login{PrivilegeKey: "sub-a"})
	r.NoError(err)
	r.NoError(session.VerifyPing(t.Context(), &msg.Ping{PrivilegeKey: "sub-b"}))
	r.Equal(1, calls)
	r.NoError(session.VerifyNewWorkConn(t.Context(), &msg.NewWorkConn{PrivilegeKey: "sub-a"}))
	err = session.VerifyNewWorkConn(t.Context(), &msg.NewWorkConn{PrivilegeKey: "sub-b"})
	r.EqualError(err, "received different OIDC subject in login and NewWorkConn. new subject: sub-b")
}

func TestOidcAuthConsumerWithoutAdditionalScopes(t *testing.T) {
	calls := 0
	verifier := &mockTokenVerifier{recordContext: func(context.Context) { calls++ }}
	consumer := auth.NewOidcAuthVerifier(nil, verifier)
	session, err := consumer.VerifyLogin(t.Context(), &msg.Login{PrivilegeKey: "subject"})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Same(t, auth.AlwaysPassVerifier, session)
}

func TestOidcAuthConsumerParentCancellation(t *testing.T) {
	r := require.New(t)
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats, v1.AuthScopeNewWorkConns}, &mockTokenVerifier{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	session, err := consumer.VerifyLogin(ctx, &msg.Login{PrivilegeKey: "subject"})
	r.EqualError(err, "invalid OIDC token in login: context canceled")
	r.Nil(session)

	session, err = consumer.VerifyLogin(t.Context(), &msg.Login{PrivilegeKey: "subject"})
	r.NoError(err)
	err = session.VerifyPing(ctx, &msg.Ping{PrivilegeKey: "subject"})
	r.EqualError(err, "invalid OIDC token in ping: context canceled")
	err = session.VerifyNewWorkConn(ctx, &msg.NewWorkConn{PrivilegeKey: "subject"})
	r.EqualError(err, "invalid OIDC token in NewWorkConn: context canceled")
}

func TestOidcAuthConsumerNilContext(t *testing.T) {
	r := require.New(t)
	consumer := auth.NewOidcAuthVerifier([]v1.AuthScope{v1.AuthScopeHeartBeats, v1.AuthScopeNewWorkConns}, &mockTokenVerifier{})
	var ctx context.Context
	session, err := consumer.VerifyLogin(ctx, &msg.Login{PrivilegeKey: "subject"})
	r.NoError(err)
	r.NoError(session.VerifyPing(ctx, &msg.Ping{PrivilegeKey: "subject"}))
	r.NoError(session.VerifyNewWorkConn(ctx, &msg.NewWorkConn{PrivilegeKey: "subject"}))
}

func writeTestTokenResponse(w http.ResponseWriter, token string, expiresIn int) {
	response := map[string]any{
		"access_token": token,
		"token_type":   "Bearer",
	}
	if expiresIn > 0 {
		response["expires_in"] = expiresIn
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func TestOidcAuthProviderRecoversAfterTokenTimeout(t *testing.T) {
	r := require.New(t)
	auth.SetOIDCRequestTimeoutForTest(t, 150*time.Millisecond)
	var recovered atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !recovered.Load() {
			stallOIDCRequest(t, req)
			return
		}
		writeTestTokenResponse(w, "recovered-token", 0)
	}))
	defer server.Close()

	provider, err := auth.NewOidcAuthSetter([]v1.AuthScope{v1.AuthScopeHeartBeats}, v1.AuthOIDCClientConfig{
		ClientID:         "test-client",
		ClientSecret:     "test-secret",
		TokenEndpointURL: server.URL,
	})
	r.NoError(err)
	login := &msg.Login{}
	r.ErrorContains(provider.SetLogin(login), context.DeadlineExceeded.Error())

	recovered.Store(true)
	r.NoError(provider.SetLogin(login))
	r.Equal("recovered-token", login.PrivilegeKey)
	// A response without an expiry also exercises the fallback context on refresh.
	ping := &msg.Ping{}
	r.NoError(provider.SetPing(ping))
	r.Equal("recovered-token", ping.PrivilegeKey)
}

func TestOidcTokenSourceAuthProviderExecTimeout(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("requires sleep")
	}
	const timeout = 150 * time.Millisecond
	auth.SetOIDCRequestTimeoutForTest(t, timeout)
	provider := auth.NewOidcTokenSourceAuthSetter(nil, &v1.ValueSource{
		Type: "exec",
		Exec: &v1.ExecSource{Command: sleep, Args: []string{"5"}},
	})
	start := time.Now()
	err = provider.SetLogin(&msg.Login{})
	require.ErrorContains(t, err, "failed to execute command")
	require.GreaterOrEqual(t, time.Since(start), timeout)
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestOidcTokenSourceAuthProviderSkipsUnconfiguredScopes(t *testing.T) {
	// This source would fail validation if either method tried to resolve it.
	provider := auth.NewOidcTokenSourceAuthSetter(nil, &v1.ValueSource{})
	ping := &msg.Ping{PrivilegeKey: "unchanged"}
	conn := &msg.NewWorkConn{PrivilegeKey: "unchanged"}
	require.NoError(t, provider.SetPing(ping))
	require.NoError(t, provider.SetNewWorkConn(conn))
	require.Equal(t, "unchanged", ping.PrivilegeKey)
	require.Equal(t, "unchanged", conn.PrivilegeKey)
}

func TestOidcAuthProviderFallsBackWhenNoExpiry(t *testing.T) {
	r := require.New(t)

	var requestCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requestCount.Add(1)
		writeTestTokenResponse(w, "fresh-test-token", 0)
	}))
	defer tokenServer.Close()

	provider, err := auth.NewOidcAuthSetter(
		[]v1.AuthScope{v1.AuthScopeHeartBeats},
		v1.AuthOIDCClientConfig{
			ClientID:         "test-client",
			ClientSecret:     "test-secret",
			TokenEndpointURL: tokenServer.URL,
		},
	)
	r.NoError(err)

	// Constructor no longer fetches a token eagerly.
	// The first SetLogin triggers the adaptive probe.
	r.Equal(int32(0), requestCount.Load())

	loginMsg := &msg.Login{}
	err = provider.SetLogin(loginMsg)
	r.NoError(err)
	r.Equal("fresh-test-token", loginMsg.PrivilegeKey)

	for range 3 {
		pingMsg := &msg.Ping{}
		err = provider.SetPing(pingMsg)
		r.NoError(err)
		r.Equal("fresh-test-token", pingMsg.PrivilegeKey)
	}

	// 1 probe (login) + 3 pings = 4 requests (probe doubles as the login token fetch)
	r.Equal(int32(4), requestCount.Load(), "each call should fetch a fresh token when expires_in is missing")
}

func TestOidcAuthProviderCachesToken(t *testing.T) {
	r := require.New(t)

	var requestCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requestCount.Add(1)
		writeTestTokenResponse(w, "cached-test-token", 3600)
	}))
	defer tokenServer.Close()

	provider, err := auth.NewOidcAuthSetter(
		[]v1.AuthScope{v1.AuthScopeHeartBeats},
		v1.AuthOIDCClientConfig{
			ClientID:         "test-client",
			ClientSecret:     "test-secret",
			TokenEndpointURL: tokenServer.URL,
		},
	)
	r.NoError(err)

	// Constructor no longer fetches eagerly; first SetLogin triggers the probe.
	r.Equal(int32(0), requestCount.Load())

	// SetLogin triggers the adaptive probe and caches the token.
	loginMsg := &msg.Login{}
	err = provider.SetLogin(loginMsg)
	r.NoError(err)
	r.Equal("cached-test-token", loginMsg.PrivilegeKey)
	r.Equal(int32(1), requestCount.Load())

	// Subsequent calls should also reuse the cached token
	for range 5 {
		pingMsg := &msg.Ping{}
		err = provider.SetPing(pingMsg)
		r.NoError(err)
		r.Equal("cached-test-token", pingMsg.PrivilegeKey)
	}
	r.Equal(int32(1), requestCount.Load(), "token endpoint should only be called once; cached token should be reused")
}

func TestOidcAuthProviderRetriesOnInitialFailure(t *testing.T) {
	r := require.New(t)

	var requestCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := requestCount.Add(1)
		// The oauth2 library retries once internally, so we need two
		// consecutive failures to surface an error to the caller.
		if n <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "temporarily_unavailable",
				"error_description": "service is starting up",
			})
			return
		}
		writeTestTokenResponse(w, "retry-test-token", 3600)
	}))
	defer tokenServer.Close()

	// Constructor succeeds even though the IdP is "down".
	provider, err := auth.NewOidcAuthSetter(
		[]v1.AuthScope{v1.AuthScopeHeartBeats},
		v1.AuthOIDCClientConfig{
			ClientID:         "test-client",
			ClientSecret:     "test-secret",
			TokenEndpointURL: tokenServer.URL,
		},
	)
	r.NoError(err)
	r.Equal(int32(0), requestCount.Load())

	// First SetLogin hits the IdP, which returns an error (after internal retry).
	loginMsg := &msg.Login{}
	err = provider.SetLogin(loginMsg)
	r.Error(err)
	r.Equal(int32(2), requestCount.Load())

	// Second SetLogin retries and succeeds.
	err = provider.SetLogin(loginMsg)
	r.NoError(err)
	r.Equal("retry-test-token", loginMsg.PrivilegeKey)
	r.Equal(int32(3), requestCount.Load())

	// Subsequent calls use cached token.
	pingMsg := &msg.Ping{}
	err = provider.SetPing(pingMsg)
	r.NoError(err)
	r.Equal("retry-test-token", pingMsg.PrivilegeKey)
	r.Equal(int32(3), requestCount.Load())
}

func TestNewOidcAuthSetterRejectsInvalidStaticConfig(t *testing.T) {
	r := require.New(t)
	tokenServer := httptest.NewServer(http.NotFoundHandler())
	defer tokenServer.Close()

	_, err := auth.NewOidcAuthSetter(nil, v1.AuthOIDCClientConfig{
		ClientID:         "test-client",
		TokenEndpointURL: "://bad",
	})
	r.Error(err)
	r.Contains(err.Error(), "auth.oidc.tokenEndpointURL")

	_, err = auth.NewOidcAuthSetter(nil, v1.AuthOIDCClientConfig{
		TokenEndpointURL: tokenServer.URL,
	})
	r.Error(err)
	r.Contains(err.Error(), "auth.oidc.clientID is required")

	_, err = auth.NewOidcAuthSetter(nil, v1.AuthOIDCClientConfig{
		ClientID:         "test-client",
		TokenEndpointURL: tokenServer.URL,
		AdditionalEndpointParams: map[string]string{
			"scope": "profile",
		},
	})
	r.Error(err)
	r.Contains(err.Error(), "auth.oidc.additionalEndpointParams.scope is not allowed; use auth.oidc.scope instead")

	_, err = auth.NewOidcAuthSetter(nil, v1.AuthOIDCClientConfig{
		ClientID:                 "test-client",
		TokenEndpointURL:         tokenServer.URL,
		Audience:                 "api",
		AdditionalEndpointParams: map[string]string{"audience": "override"},
	})
	r.Error(err)
	r.Contains(err.Error(), "cannot specify both auth.oidc.audience and auth.oidc.additionalEndpointParams.audience")
}

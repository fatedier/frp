package auth_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/auth"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
)

func TestTokenAuthSessionVerifier(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	token := auth.NewTokenAuth([]v1.AuthScope{v1.AuthScopeHeartBeats, v1.AuthScopeNewWorkConns}, "test-token")
	login := &msg.Login{}
	session, err := token.VerifyLogin(ctx, login)
	r.ErrorContains(err, "token in login doesn't match")
	r.Nil(session)

	r.NoError(token.SetLogin(login))
	session, err = token.VerifyLogin(ctx, login)
	r.NoError(err)
	r.Same(token, session)
	ping := &msg.Ping{}
	r.ErrorContains(session.VerifyPing(ctx, ping), "token in heartbeat doesn't match")
	r.NoError(token.SetPing(ping))
	r.NoError(session.VerifyPing(ctx, ping))
	work := &msg.NewWorkConn{}
	r.ErrorContains(session.VerifyNewWorkConn(ctx, work), "token in NewWorkConn doesn't match")
	r.NoError(token.SetNewWorkConn(work))
	r.NoError(session.VerifyNewWorkConn(ctx, work))
}

func TestAlwaysPassSessionVerifier(t *testing.T) {
	ctx := t.Context()
	login := &msg.Login{}
	var session auth.SessionVerifier
	var err error
	allocs := testing.AllocsPerRun(100, func() {
		session, err = auth.AlwaysPassVerifier.VerifyLogin(ctx, login)
	})
	require.Zero(t, allocs)
	require.NoError(t, err)
	require.Same(t, auth.AlwaysPassVerifier, session)
	require.NoError(t, session.VerifyPing(ctx, &msg.Ping{}))
	require.NoError(t, session.VerifyNewWorkConn(ctx, &msg.NewWorkConn{}))
}

func TestBuildAuthTokenSourceExecTimeout(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("requires sleep")
	}

	const timeout = 150 * time.Millisecond
	auth.SetTokenSourceResolveTimeoutForTest(t, timeout)
	source := &v1.ValueSource{
		Type: "exec",
		Exec: &v1.ExecSource{Command: sleep, Args: []string{"5"}},
	}

	t.Run("client", func(t *testing.T) {
		start := time.Now()
		clientAuth, err := auth.BuildClientAuth(&v1.AuthClientConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		elapsed := time.Since(start)
		require.Nil(t, clientAuth)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "failed to resolve auth.tokenSource")
		require.ErrorContains(t, err, "failed to execute command")
		require.GreaterOrEqual(t, elapsed, timeout)
		require.Less(t, elapsed, 2*time.Second)
	})

	t.Run("server", func(t *testing.T) {
		start := time.Now()
		serverAuth, err := auth.BuildServerAuth(&v1.AuthServerConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		elapsed := time.Since(start)
		require.Nil(t, serverAuth)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "failed to resolve auth.tokenSource")
		require.ErrorContains(t, err, "failed to execute command")
		require.GreaterOrEqual(t, elapsed, timeout)
		require.Less(t, elapsed, 2*time.Second)
	})
}

func TestBuildAuthTokenSourceSuccess(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		tokenFile := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(tokenFile, []byte("  file-secret-token\n"), 0o600))
		source := &v1.ValueSource{
			Type: "file",
			File: &v1.FileSource{Path: tokenFile},
		}

		clientAuth, err := auth.BuildClientAuth(&v1.AuthClientConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("file-secret-token"), clientAuth.EncryptionKey())

		serverAuth, err := auth.BuildServerAuth(&v1.AuthServerConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("file-secret-token"), serverAuth.EncryptionKey())

		login := &msg.Login{}
		require.NoError(t, clientAuth.Setter.SetLogin(login))
		_, err = serverAuth.Verifier.VerifyLogin(t.Context(), login)
		require.NoError(t, err)
	})

	t.Run("exec", func(t *testing.T) {
		echo, err := exec.LookPath("echo")
		if err != nil {
			t.Skip("requires echo")
		}
		source := &v1.ValueSource{
			Type: "exec",
			Exec: &v1.ExecSource{Command: echo, Args: []string{"exec-secret-token"}},
		}

		clientAuth, err := auth.BuildClientAuth(&v1.AuthClientConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("exec-secret-token"), clientAuth.EncryptionKey())

		serverAuth, err := auth.BuildServerAuth(&v1.AuthServerConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		require.NoError(t, err)
		require.Equal(t, []byte("exec-secret-token"), serverAuth.EncryptionKey())

		login := &msg.Login{}
		require.NoError(t, clientAuth.Setter.SetLogin(login))
		_, err = serverAuth.Verifier.VerifyLogin(t.Context(), login)
		require.NoError(t, err)
	})

	t.Run("non-timeout exec error is not wrapped as deadline exceeded", func(t *testing.T) {
		source := &v1.ValueSource{
			Type: "exec",
			Exec: &v1.ExecSource{Command: filepath.Join(t.TempDir(), "missing-token-cmd")},
		}

		clientAuth, err := auth.BuildClientAuth(&v1.AuthClientConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		require.Nil(t, clientAuth)
		require.ErrorContains(t, err, "failed to resolve auth.tokenSource")
		require.NotErrorIs(t, err, context.DeadlineExceeded)

		serverAuth, err := auth.BuildServerAuth(&v1.AuthServerConfig{
			Method:      v1.AuthMethodToken,
			TokenSource: source,
		})
		require.Nil(t, serverAuth)
		require.ErrorContains(t, err, "failed to resolve auth.tokenSource")
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})
}

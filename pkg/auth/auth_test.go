package auth_test

import (
	"testing"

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

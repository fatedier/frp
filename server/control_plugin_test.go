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

package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/server"
	"github.com/fatedier/frp/pkg/proto/wire"
)

type blockedPluginCall struct {
	op   string
	done <-chan struct{}
}

func newBlockingPluginService(t *testing.T, timeout int, ops ...string) (*Service, <-chan blockedPluginCall) {
	t.Helper()
	calls := make(chan blockedPluginCall, 4)
	stop := make(chan struct{})
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req plugin.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Header.Get("X-Frp-Reqid") == "" {
			t.Errorf("invalid plugin request, decode error %v", err)
			return
		}
		calls <- blockedPluginCall{req.Op, r.Context().Done()}
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	t.Cleanup(func() {
		close(stop)
		h.Close()
	})

	svr, listener, _ := newLifecycleTestService(t, false)
	svr.pluginManager.Register(plugin.NewHTTPPluginOptions(v1.HTTPPluginOptions{
		Addr: h.URL, Ops: ops, TimeoutSeconds: timeout,
	}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		svr.Run(t.Context())
	}()
	t.Cleanup(func() {
		_ = svr.Close()
		waitForSignal(t, done, "service shutdown")
	})
	waitForSignal(t, listener.accepted, "service startup")
	return svr, calls
}

func TestControlCancelsHTTPPlugin(t *testing.T) {
	for _, tc := range []struct {
		action, op string
		message    msg.Message
	}{
		{"close", plugin.OpPing, &msg.Ping{}},
		{"close", plugin.OpNewProxy, &msg.NewProxy{ProxyName: "pending", ProxyType: "tcp"}},
		{"replace", plugin.OpPing, &msg.Ping{}},
		{"replace", plugin.OpNewProxy, &msg.NewProxy{ProxyName: "pending", ProxyType: "tcp"}},
	} {
		t.Run(tc.action+"/"+tc.op, func(t *testing.T) {
			svr, calls := newBlockingPluginService(t, 30, tc.op, plugin.OpCloseProxy)
			ctl, _, _, conn := newYamuxTestControl(t, svr)
			port := freeLifecycleTCPPort(t)
			_, err := ctl.RegisterProxy(&msg.NewProxy{ProxyName: "active", ProxyType: "tcp", RemotePort: port})
			require.NoError(t, err)
			require.True(t, svr.pxyManager.Exist("active"))

			require.NoError(t, conn.WriteMsg(tc.message))
			call := waitForResult(t, calls, "blocked plugin")
			require.Equal(t, tc.op, call.op)
			switch tc.action {
			case "close":
				require.NoError(t, ctl.Close())
			case "replace":
				result := make(chan error, 1)
				go func() {
					_, _, err := registerLifecycleTestControl(svr)
					result <- err
				}()
				require.NoError(t, waitForResult(t, result, "same run ID handoff"))
			}

			waitForSignal(t, call.done, "HTTP request cancellation")
			waitForSignal(t, ctl.msgDispatcher.Done(), "dispatcher exit")
			waitForControlDone(t, ctl)
			require.False(t, svr.pxyManager.Exist("active"))
			require.False(t, svr.pxyManager.Exist("pending"))
			_, err = svr.rc.TCPPortManager.Acquire("next", port)
			require.NoError(t, err, "the port must be free and bindable")
			svr.rc.TCPPortManager.Release(port)

			notification := waitForResult(t, calls, "CloseProxy notification")
			require.Equal(t, plugin.OpCloseProxy, notification.op)
			select {
			case <-notification.done:
				t.Fatal("control shutdown canceled CloseProxy")
			default:
			}
			require.NoError(t, svr.Close())
			waitForSignal(t, notification.done, "service shutdown to cancel CloseProxy")
		})
	}
}

func TestControlHTTPPluginTimeoutPreservesOrder(t *testing.T) {
	svr, calls := newBlockingPluginService(t, 1, plugin.OpPing)
	ctl, _, _, conn := newYamuxTestControl(t, svr)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, conn.WriteMsg(&msg.Ping{}))
	call := waitForResult(t, calls, "Ping plugin")
	port := freeLifecycleTCPPort(t)
	require.NoError(t, conn.WriteMsg(&msg.NewProxy{ProxyName: "next", ProxyType: "tcp", RemotePort: port}))

	var pong msg.Pong
	require.NoError(t, conn.ReadMsgInto(&pong))
	require.NotEmpty(t, pong.Error)
	waitForSignal(t, call.done, "Ping timeout")
	var resp msg.NewProxyResp
	require.NoError(t, conn.ReadMsgInto(&resp))
	require.Equal(t, "next", resp.ProxyName)
	require.Empty(t, resp.Error)
	require.NoError(t, ctl.Close())
	waitForControlDone(t, ctl)
	require.False(t, svr.pxyManager.Exist("next"))
}

func TestHTTPPluginConnectionLifetimes(t *testing.T) {
	svr, calls := newBlockingPluginService(t, 30, plugin.OpLogin, plugin.OpNewWorkConn, plugin.OpNewUserConn)
	ctl, _, _, _ := newYamuxTestControl(t, svr)
	port := freeLifecycleTCPPort(t)
	_, err := ctl.RegisterProxy(&msg.NewProxy{ProxyName: "active", ProxyType: "tcp", RemotePort: port})
	require.NoError(t, err)
	user, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 3*time.Second)
	require.NoError(t, err)
	defer user.Close()
	userCall := waitForResult(t, calls, "NewUserConn plugin")
	require.Equal(t, plugin.OpNewUserConn, userCall.op)
	require.NoError(t, ctl.CloseProxy(&msg.CloseProxy{ProxyName: "active"}))
	waitForSignal(t, userCall.done, "proxy close to cancel NewUserConn")

	result := make(chan error, 1)
	go func() {
		c := newCountingCloseConn()
		result <- registerWorkConnAsCaller(svr, msg.NewConn(c, msg.NewV1ReadWriter(c)),
			&msg.NewWorkConn{RunID: ctl.RunID()}, wire.ProtocolV1, false)
	}()
	workCall := waitForResult(t, calls, "NewWorkConn plugin")
	require.Equal(t, plugin.OpNewWorkConn, workCall.op)
	require.NoError(t, ctl.Close())
	waitForSignal(t, workCall.done, "control close to cancel NewWorkConn")
	require.Error(t, waitForResult(t, result, "work connection rejection"))

	client, server := net.Pipe()
	defer client.Close()
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	go svr.handleConnection(context.Background(), server, true, nil, nil)
	require.NoError(t, msg.WriteMsg(client, &msg.Login{}))
	loginCall := waitForResult(t, calls, "Login plugin")
	require.Equal(t, plugin.OpLogin, loginCall.op)
	require.NoError(t, svr.Close())
	waitForSignal(t, loginCall.done, "service shutdown to cancel Login")
	var loginResp msg.LoginResp
	require.NoError(t, msg.ReadMsgInto(client, &loginResp))
	require.NotEmpty(t, loginResp.Error)
}

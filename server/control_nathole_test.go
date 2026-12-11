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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/nathole"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/server/controller"
)

type natHoleTestSender struct {
	messages chan msg.Message
}

func (s *natHoleTestSender) Send(m msg.Message) error {
	s.messages <- m
	return nil
}

func TestHandleNatHoleVisitorUsesLoginUserOnBothPaths(t *testing.T) {
	natHoleController, err := nathole.NewController(time.Hour)
	require.NoError(t, err)
	_, err = natHoleController.ListenClient("alice.secret", "shared-secret", []string{"alice"})
	require.NoError(t, err)

	sender := &natHoleTestSender{messages: make(chan msg.Message, 2)}
	ctl := &Control{
		sessionCtx: &SessionContext{
			LoginMsg: &msg.Login{User: "mallory"},
			RC: &controller.ResourceController{
				NatHoleController: natHoleController,
			},
		},
		msgTransporter: transport.NewMessageTransporter(sender),
	}

	now := time.Now().Unix()
	for _, preCheck := range []bool{true, false} {
		visitor := &msg.NatHoleVisitor{
			TransactionID: fmt.Sprintf("transaction-%t", preCheck),
			ProxyName:     "alice.secret",
			PreCheck:      preCheck,
			SignKey:       util.GetAuthKey("shared-secret", now),
			Timestamp:     now,
		}
		ctl.handleNatHoleVisitor(visitor)

		select {
		case m := <-sender.messages:
			resp, ok := m.(*msg.NatHoleResp)
			require.True(t, ok)
			require.Equal(t, "xtcp visitor user [mallory] not allowed for [alice.secret]", resp.Error)
		case <-time.After(time.Second):
			t.Fatalf("no response for pre_check=%t", preCheck)
		}
	}
}

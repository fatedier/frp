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

package nathole

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/util"
)

const (
	testProxyName    = "alice.secret"
	testSecretKey    = "shared-secret"
	testAllowedUser  = "alice"
	testOtherUser    = "mallory"
	testNotAllowed   = "xtcp visitor user [mallory] not allowed for [alice.secret]"
	testSignatureErr = "xtcp connection of [alice.secret] auth failed"
)

type captureMessageSender struct {
	messages chan msg.Message
}

func newCaptureMessageSender() *captureMessageSender {
	return &captureMessageSender{messages: make(chan msg.Message, 4)}
}

func (s *captureMessageSender) Send(m msg.Message) error {
	s.messages <- m
	return nil
}

func newTestController(t *testing.T, allowUsers []string) (*Controller, chan string) {
	t.Helper()
	controller, err := NewController(time.Hour)
	require.NoError(t, err)
	sidCh, err := controller.ListenClient(testProxyName, testSecretKey, allowUsers)
	require.NoError(t, err)
	return controller, sidCh
}

func newVisitorMessage(t *testing.T, validSignKey bool) *msg.NatHoleVisitor {
	t.Helper()
	now := time.Now().Unix()
	secretKey := testSecretKey
	if !validSignKey {
		secretKey = "wrong-secret"
	}
	return &msg.NatHoleVisitor{
		TransactionID: "visitor-transaction",
		ProxyName:     testProxyName,
		SignKey:       util.GetAuthKey(secretKey, now),
		Timestamp:     now,
	}
}

func requireRejection(t *testing.T, controller *Controller, sidCh chan string, visitorUser string, validSignKey bool, wantErr string) {
	t.Helper()
	sender := newCaptureMessageSender()
	transporter := transport.NewMessageTransporter(sender)

	go controller.HandleVisitor(newVisitorMessage(t, validSignKey), transporter, visitorUser)

	select {
	case m := <-sender.messages:
		resp, ok := m.(*msg.NatHoleResp)
		require.True(t, ok)
		require.Equal(t, wantErr, resp.Error)
	case <-time.After(time.Second):
		t.Fatal("no rejection response; the visitor may have been admitted")
	}

	controller.mu.RLock()
	require.Empty(t, controller.sessions)
	controller.mu.RUnlock()

	select {
	case sid := <-sidCh:
		t.Fatalf("unexpected session %q", sid)
	default:
	}
}

func requireSession(t *testing.T, controller *Controller, sidCh chan string, visitorUser string) {
	t.Helper()
	sender := newCaptureMessageSender()
	transporter := transport.NewMessageTransporter(sender)
	visitor := newVisitorMessage(t, true)

	go controller.HandleVisitor(visitor, transporter, visitorUser)

	var sid string
	select {
	case sid = <-sidCh:
		require.NotEmpty(t, sid)
	case <-time.After(2 * time.Second):
		t.Fatal("visitor was not admitted")
	}

	// Unblock HandleVisitor from waiting for the client message. The NAT
	// analysis and the post-analysis sleep that follow do not affect the
	// admission decision asserted above, and the test does not wait for them.
	controller.HandleClient(&msg.NatHoleClient{
		TransactionID: "client-transaction",
		ProxyName:     visitor.ProxyName,
		Sid:           sid,
	}, transporter)
}

func TestHandleVisitorPreCheckChecksAllowUsers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allowUsers []string
		visitor    string
		wantErr    string
	}{
		{name: "allowed user", allowUsers: []string{testAllowedUser}, visitor: testAllowedUser},
		{name: "not allowed user", allowUsers: []string{testAllowedUser}, visitor: testOtherUser, wantErr: testNotAllowed},
		{name: "wildcard", allowUsers: []string{"*"}, visitor: testOtherUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, _ := newTestController(t, tc.allowUsers)
			sender := newCaptureMessageSender()
			visitor := newVisitorMessage(t, true)
			visitor.PreCheck = true

			controller.HandleVisitor(visitor, transport.NewMessageTransporter(sender), tc.visitor)

			resp, ok := (<-sender.messages).(*msg.NatHoleResp)
			require.True(t, ok)
			require.Equal(t, tc.wantErr, resp.Error)
		})
	}
}

func TestHandleVisitorSessionPathChecksAllowUsers(t *testing.T) {
	t.Run("allows listed user", func(t *testing.T) {
		controller, sidCh := newTestController(t, []string{testAllowedUser, "bob"})
		requireSession(t, controller, sidCh, "bob")
	})

	t.Run("allows owner when allowUsers was defaulted", func(t *testing.T) {
		// server/proxy/xtcp.go replaces an empty allowUsers with the proxy
		// owner's user before calling ListenClient. This is the list the
		// controller receives for an owner named alice.
		controller, sidCh := newTestController(t, []string{testAllowedUser})
		requireSession(t, controller, sidCh, testAllowedUser)
	})

	t.Run("allows any user with wildcard", func(t *testing.T) {
		controller, sidCh := newTestController(t, []string{"*"})
		requireSession(t, controller, sidCh, testOtherUser)
	})

	t.Run("rejects user not in allowUsers", func(t *testing.T) {
		controller, sidCh := newTestController(t, []string{testAllowedUser})
		requireRejection(t, controller, sidCh, testOtherUser, true, testNotAllowed)
	})

	t.Run("rejects visitor that skips precheck", func(t *testing.T) {
		// A modified visitor sends the session request (pre_check=false)
		// directly. This is the regression test for the missing check.
		controller, sidCh := newTestController(t, []string{testAllowedUser})
		requireRejection(t, controller, sidCh, testOtherUser, true, testNotAllowed)
	})

	t.Run("rejects disallowed user with wrong sign key as auth failure", func(t *testing.T) {
		// The signature is checked before allowUsers, so a client without the
		// proxy secret key learns nothing about the allowlist from this path.
		controller, sidCh := newTestController(t, []string{testAllowedUser})
		requireRejection(t, controller, sidCh, testOtherUser, false, testSignatureErr)
	})
}

func TestSessionConcurrentClientAndReport(t *testing.T) {
	controller, sidCh := newTestController(t, []string{testAllowedUser})
	sender := newCaptureMessageSender()
	transporter := transport.NewMessageTransporter(sender)
	// Valid mapped addresses let the NAT classification succeed, so analysis
	// writes the report fields that HandleReport reads.
	mappedAddrs := []string{"127.0.0.1:2000", "127.0.0.1:2001"}
	visitor := newVisitorMessage(t, true)
	visitor.MappedAddrs = mappedAddrs

	go controller.HandleVisitor(visitor, transporter, testAllowedUser)

	var sid string
	select {
	case sid = <-sidCh:
		require.NotEmpty(t, sid)
	case <-time.After(2 * time.Second):
		t.Fatal("visitor was not admitted")
	}

	clientMsg := &msg.NatHoleClient{
		TransactionID: "client-transaction",
		ProxyName:     visitor.ProxyName,
		Sid:           sid,
		MappedAddrs:   mappedAddrs,
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	defer func() {
		close(stop)
		<-done
	}()
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				controller.HandleClient(clientMsg, transporter)
				controller.HandleReport(&msg.NatHoleReport{Sid: sid, Success: true})
			}
		}
	}()

	// Responses are sent only after NAT analysis succeeds, so receiving both
	// without an error proves that HandleReport raced with real analysis
	// results instead of reading default values.
	for i := 0; i < 2; i++ {
		select {
		case m := <-sender.messages:
			resp, ok := m.(*msg.NatHoleResp)
			require.True(t, ok)
			require.Empty(t, resp.Error)
		case <-time.After(2 * time.Second):
			t.Fatal("analysis did not finish; responses were not sent")
		}
	}
}

func TestHandleVisitorSessionPathWrongSignKeyForAllowedUser(t *testing.T) {
	controller, sidCh := newTestController(t, []string{testAllowedUser})
	requireRejection(t, controller, sidCh, testAllowedUser, false, testSignatureErr)
}

func TestHandleVisitorReturnsWhenClientCloses(t *testing.T) {
	controller, _ := newTestController(t, []string{"*"})
	sender := newCaptureMessageSender()

	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.HandleVisitor(newVisitorMessage(t, true), transport.NewMessageTransporter(sender), testAllowedUser)
	}()

	// The session is stored right before the visitor waits for the client to take the sid.
	require.Eventually(t, func() bool {
		controller.mu.RLock()
		defer controller.mu.RUnlock()
		return len(controller.sessions) == 1
	}, time.Second, time.Millisecond)
	controller.CloseClient(testProxyName)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("HandleVisitor is still blocked after the client was closed")
	}
	require.Empty(t, controller.sessions)
	resp, ok := (<-sender.messages).(*msg.NatHoleResp)
	require.True(t, ok)
	require.Equal(t, "visitor-transaction", resp.TransactionID)
	require.Equal(t, "xtcp server for [alice.secret] is closed", resp.Error)
}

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

package transport

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
)

type messageSenderFunc func(msg.Message) error

func (f messageSenderFunc) Send(m msg.Message) error {
	return f(m)
}

func TestMessageTransporterDoCancelAndDispatchRace(t *testing.T) {
	tr := NewMessageTransporter(messageSenderFunc(func(msg.Message) error {
		return nil
	}))

	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		resp := &msg.NatHoleResp{TransactionID: "tx-race"}
		start := make(chan struct{})

		var (
			wg  sync.WaitGroup
			got msg.Message
			err error
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			got, err = tr.Do(ctx, &msg.NatHoleVisitor{}, "tx-race", msg.TypeNameNatHoleResp)
		}()
		go func() {
			defer wg.Done()
			<-start
			cancel()
		}()
		go func() {
			defer wg.Done()
			<-start
			tr.DispatchWithType(resp, msg.TypeNameNatHoleResp, "tx-race")
		}()
		close(start)
		wg.Wait()

		if err != nil {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.Same(t, resp, got)
		}
	}
}

func TestMessageTransporterDuplicateDispatchDoesNotBlock(t *testing.T) {
	var tr MessageTransporter
	first := &msg.NatHoleResp{TransactionID: "tx-dup", Error: "first"}
	second := &msg.NatHoleResp{TransactionID: "tx-dup", Error: "second"}

	var firstOK, secondOK bool
	tr = NewMessageTransporter(messageSenderFunc(func(msg.Message) error {
		firstOK = tr.DispatchWithType(first, msg.TypeNameNatHoleResp, "tx-dup")
		secondOK = tr.DispatchWithType(second, msg.TypeNameNatHoleResp, "tx-dup")
		return nil
	}))

	require.False(t, tr.DispatchWithType(first, msg.TypeNameNatHoleResp, "missing"))

	got, err := tr.Do(t.Context(), &msg.NatHoleVisitor{}, "tx-dup", msg.TypeNameNatHoleResp)
	require.NoError(t, err)
	require.True(t, firstOK)
	require.False(t, secondOK)
	require.Same(t, first, got)
}

func TestMessageTransporterUnregisterPreservesNewerRegistration(t *testing.T) {
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondRegistered := make(chan struct{})
	var sendCount atomic.Int32

	tr := NewMessageTransporter(messageSenderFunc(func(msg.Message) error {
		if sendCount.Add(1) == 1 {
			close(firstEntered)
			<-releaseFirst
			return errors.New("first send failed")
		}
		close(secondRegistered)
		return nil
	}))

	firstDone := make(chan error, 1)
	go func() {
		_, err := tr.Do(t.Context(), &msg.NatHoleVisitor{}, "tx-shared", msg.TypeNameNatHoleResp)
		firstDone <- err
	}()
	<-firstEntered

	secondResp := make(chan msg.Message, 1)
	secondErr := make(chan error, 1)
	go func() {
		resp, err := tr.Do(t.Context(), &msg.NatHoleVisitor{}, "tx-shared", msg.TypeNameNatHoleResp)
		secondResp <- resp
		secondErr <- err
	}()
	<-secondRegistered

	// Let the first Do fail and run its deferred unregister after the second Do registered.
	close(releaseFirst)
	require.Error(t, <-firstDone)

	want := &msg.NatHoleResp{TransactionID: "tx-shared"}
	require.True(t, tr.Dispatch(want, "tx-shared"))
	require.NoError(t, <-secondErr)
	require.Same(t, want, <-secondResp)
}

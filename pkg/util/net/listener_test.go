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

package net

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	goliblog "github.com/fatedier/golib/log"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/util/log"
)

type scriptedListener struct {
	conn     net.Conn
	errs     []error // A nil entry accepts conn. After the last entry the listener is closed.
	attempts []time.Time
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	i := len(l.attempts)
	l.attempts = append(l.attempts, time.Now())
	if i >= len(l.errs) {
		return nil, net.ErrClosed
	}
	if err := l.errs[i]; err != nil {
		return nil, err
	}
	return l.conn, nil
}

func (*scriptedListener) Close() error   { return nil }
func (*scriptedListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestAcceptWithRetryWrappedErrorAndBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		t.Cleanup(log.SetLogger(log.WarnLevel, goliblog.WithOutput(&logs)))

		acceptErr := &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
		wrapped := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", acceptErr))
		want := []time.Duration{
			5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond,
			80 * time.Millisecond, 160 * time.Millisecond, 320 * time.Millisecond, 640 * time.Millisecond,
			time.Second, time.Second,
		}
		ln := &scriptedListener{errs: slices.Repeat([]error{wrapped}, len(want))}
		var delays []time.Duration
		got, err := AcceptWithRetry(ln, func(err error, delay time.Duration) {
			require.Same(t, wrapped, err)
			require.Equal(t, ln.attempts[len(delays)], time.Now(), "callback must precede sleep")
			delays = append(delays, delay)
		})
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, got)
		require.Equal(t, want, delays)
		require.Len(t, ln.attempts, len(want)+1)
		for i, delay := range want {
			require.Equal(t, delay, ln.attempts[i+1].Sub(ln.attempts[i]))
		}
		require.Empty(t, logs.String(), "callback replaces the default warning")
	})
}

func TestAcceptWithRetryResetsAfterSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		temp := &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
		ln := &scriptedListener{conn: conn, errs: []error{temp, temp, nil, temp}}
		var delays []time.Duration
		onRetry := func(_ error, delay time.Duration) { delays = append(delays, delay) }

		got, err := AcceptWithRetry(ln, onRetry)
		require.NoError(t, err)
		require.Same(t, conn, got)
		got, err = AcceptWithRetry(ln, onRetry)
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, got)
		require.Equal(t, []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 5 * time.Millisecond}, delays)
	})
}

func TestAcceptWithRetryDefaultWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		t.Cleanup(log.SetLogger(log.WarnLevel, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
		temp := &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
		ln := &scriptedListener{errs: []error{temp}}
		start := time.Now()
		conn, err := AcceptWithRetry(ln, nil)
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, conn)
		require.Equal(t, 5*time.Millisecond, time.Since(start))
		require.Equal(t, 1, strings.Count(logs.String(), "\n"))
		require.Contains(t, logs.String(), "[W] temporary accept error: "+temp.Error()+", retrying in 5ms")
	})
}

func TestAcceptWithRetryReturnsImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		for _, tc := range []struct {
			conn net.Conn
			err  error
		}{
			{conn, nil},
			{nil, errors.New("accept failed")},
			{nil, fmt.Errorf("listener: %w", &net.OpError{Op: "accept", Err: net.ErrClosed})},
		} {
			ln := &scriptedListener{conn: tc.conn, errs: []error{tc.err}}
			start := time.Now()
			got, err := AcceptWithRetry(ln, func(error, time.Duration) {
				t.Fatal("unexpected retry")
			})
			require.Equal(t, tc.err, err)
			require.Equal(t, tc.conn, got)
			require.Len(t, ln.attempts, 1)
			require.Zero(t, time.Since(start))
		}
	})
}

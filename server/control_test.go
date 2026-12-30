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
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	goliblog "github.com/fatedier/golib/log"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/auth"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/server"
	"github.com/fatedier/frp/pkg/util/log"
	"github.com/fatedier/frp/server/controller"
	"github.com/fatedier/frp/server/proxy"
	"github.com/fatedier/frp/server/registry"
)

func TestControlPendingReplacementFinishesWithoutStarting(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	oldCtl, oldConn := newLifecycleTestControl(t, "same-run", "client", metrics)
	newCtl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

	mustAddAndActivate(t, manager, oldCtl)

	err := manager.Add(newCtl)
	require.NoError(t, err)
	waitForControlDone(t, oldCtl)
	require.False(t, oldCtl.Start())
	require.Equal(t, []string{"deadline", "close"}, oldConn.eventsSnapshot())
	require.Equal(t, int64(0), metrics.newClients())
	require.Equal(t, int64(0), metrics.closedClients())
}

func TestNewControlPoolCountBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		poolCount     int
		maxPoolCount  int64
		wantErr       string
		wantPoolCount int
		wantCapacity  int
	}{
		{name: "negative pool count below offset", poolCount: -11, maxPoolCount: 5, wantErr: "invalid pool count"},
		{name: "negative pool count at offset", poolCount: -10, maxPoolCount: 5, wantErr: "invalid pool count"},
		{name: "negative pool count", poolCount: -1, maxPoolCount: 5, wantErr: "invalid pool count"},
		{name: "zero pool count", poolCount: 0, maxPoolCount: 5, wantPoolCount: 0, wantCapacity: 10},
		{name: "pool count capped", poolCount: 10, maxPoolCount: 5, wantPoolCount: 5, wantCapacity: 15},
		{name: "maximum int pool count capped", poolCount: math.MaxInt, maxPoolCount: 5, wantPoolCount: 5, wantCapacity: 15},
		{name: "negative maximum", poolCount: 1, maxPoolCount: -1, wantErr: "invalid max pool count"},
		{name: "maximum int64 with small client pool", poolCount: 1, maxPoolCount: math.MaxInt64, wantPoolCount: 1, wantCapacity: 11},
		{name: "maximum int client and server overflow", poolCount: math.MaxInt, maxPoolCount: math.MaxInt64, wantErr: "cannot safely add"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newDeadlineReadConn()
			msgConn := msg.NewConn(conn, msg.NewV1ReadWriter(conn))
			cfg := &v1.ServerConfig{}
			cfg.Transport.MaxPoolCount = tc.maxPoolCount

			ctl, err := NewControl(context.Background(), &SessionContext{
				RC:            &controller.ResourceController{},
				PxyManager:    proxy.NewManager(),
				PluginManager: plugin.NewManager(),
				AuthVerifier:  auth.AlwaysPassVerifier,
				Conn:          msgConn,
				LoginMsg: &msg.Login{
					RunID:     "pool-count-run",
					PoolCount: tc.poolCount,
				},
				ServerCfg: cfg,
			})
			if tc.wantErr != "" {
				require.Nil(t, ctl)
				require.ErrorContains(t, err, tc.wantErr)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.wantPoolCount, ctl.poolCount)
			require.Equal(t, tc.wantCapacity, cap(ctl.workConnCh))
			require.NoError(t, ctl.Close())
		})
	}
}

func TestControlRunningReplacementFinishesInWorker(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	oldCtl, oldConn := newLifecycleTestControl(t, "same-run", "client", metrics)
	newCtl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

	mustAddAndActivate(t, manager, oldCtl)
	require.True(t, oldCtl.Start())
	waitForSignal(t, oldConn.readStarted, "control reader to start")

	err := manager.Add(newCtl)
	require.NoError(t, err)
	waitForControlDone(t, oldCtl)
	require.Equal(t, []string{"deadline", "close"}, oldConn.eventsSnapshot())
	require.Equal(t, int64(1), metrics.newClients())
	require.Equal(t, int64(1), metrics.closedClients())

	_, ok := manager.GetByID("same-run")
	require.False(t, ok)
	require.Same(t, newCtl, currentControlForTest(manager, "same-run"))
	info, ok := clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.True(t, info.Online)
	require.Equal(t, uint64(oldCtl.ID()), info.ControlID)

	active, err := manager.Activate(newCtl)
	require.NoError(t, err)
	require.True(t, active)
	_, ok = manager.GetByID("same-run")
	require.False(t, ok)
	info, ok = clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.Equal(t, uint64(newCtl.ID()), info.ControlID)
}

func TestControlClosePendingAndRunning(t *testing.T) {
	t.Run("pending", func(t *testing.T) {
		manager := NewControlManager(registry.NewClientRegistry())
		metrics := newCountingServerMetrics()
		ctl, conn := newLifecycleTestControl(t, "pending", "pending", metrics)
		err := manager.Add(ctl)
		require.NoError(t, err)

		require.NoError(t, ctl.Close())
		waitForControlDone(t, ctl)
		require.Equal(t, []string{"deadline", "close"}, conn.eventsSnapshot())
		require.Equal(t, int64(0), metrics.newClients())
		require.Equal(t, int64(0), metrics.closedClients())
	})

	t.Run("running", func(t *testing.T) {
		manager := NewControlManager(registry.NewClientRegistry())
		metrics := newCountingServerMetrics()
		ctl, conn := newLifecycleTestControl(t, "running", "running", metrics)
		mustAddAndActivate(t, manager, ctl)
		require.True(t, ctl.Start())
		waitForSignal(t, conn.readStarted, "control reader to start")

		require.NoError(t, ctl.Close())
		waitForControlDone(t, ctl)
		require.Equal(t, []string{"deadline", "close"}, conn.eventsSnapshot())
		require.Equal(t, int64(1), metrics.newClients())
		require.Equal(t, int64(1), metrics.closedClients())
	})
}

func TestControlCloseAndReplacedAreIdempotent(t *testing.T) {
	manager := NewControlManager(registry.NewClientRegistry())
	metrics := newCountingServerMetrics()
	ctl, conn := newLifecycleTestControl(t, "same-run", "client", metrics)
	replacement, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

	err := manager.Add(ctl)
	require.NoError(t, err)
	err = manager.Add(replacement)
	require.NoError(t, err)
	require.NoError(t, ctl.Close())
	ctl.Replaced(replacement)
	require.NoError(t, ctl.Close())
	waitForControlDone(t, ctl)

	require.Equal(t, []string{"deadline", "close"}, conn.eventsSnapshot())
	require.Equal(t, int64(0), metrics.newClients())
	require.Equal(t, int64(0), metrics.closedClients())
}

func newHeartbeatTestControl(t *testing.T, timeout int64) (*Control, *deadlineReadConn, *countingServerMetrics) {
	t.Helper()
	metrics := newCountingServerMetrics()
	ctl, conn := newLifecycleTestControl(t, "heartbeat", "heartbeat", metrics)
	ctl.sessionCtx.ServerCfg.Transport.HeartbeatTimeout = timeout
	mustAddAndActivate(t, NewControlManager(registry.NewClientRegistry()), ctl)
	return ctl, conn, metrics
}

func captureHeartbeatLogs(t *testing.T) *strings.Builder {
	t.Helper()
	var logs strings.Builder
	t.Cleanup(log.SetLogger(log.WarnLevel, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
	return &logs
}

func TestControlHeartbeatTimeoutInterruptsRead(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeStart time.Duration
		wantDelay   time.Duration
	}{
		{"normal", 0, time.Second},
		{"delayed start", 250 * time.Millisecond, 750 * time.Millisecond},
		{"already expired", 2 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureHeartbeatLogs(t)
				ctl, conn, metrics := newHeartbeatTestControl(t, 1)
				time.Sleep(tc.beforeStart)
				start := time.Now()
				require.True(t, ctl.Start())
				waitForSignal(t, conn.readStarted, "control reader to start")
				waitForControlDone(t, ctl)

				require.Equal(t, tc.wantDelay, time.Since(start))
				require.Contains(t, logs.String(), "[W] heartbeat timeout\n")
				require.Equal(t, 1, strings.Count(logs.String(), "heartbeat timeout"))
				require.Nil(t, ctl.heartbeatTimer)
				require.Equal(t, []string{"deadline", "close"}, conn.eventsSnapshot())
				require.Equal(t, int64(1), metrics.newClients())
				require.Equal(t, int64(1), metrics.closedClients())
			})
		})
	}
}

type blockingHeartbeatLog struct {
	strings.Builder
	entered chan struct{}
	resume  chan struct{}
}

func (w *blockingHeartbeatLog) Write(p []byte) (int, error) {
	if w.Len() == 0 {
		close(w.entered)
		<-w.resume
	}
	return w.Builder.Write(p)
}

func TestControlHeartbeatBlockedLogDoesNotBlockClose(t *testing.T) {
	var logs blockingHeartbeatLog
	t.Cleanup(log.SetLogger(log.WarnLevel, goliblog.WithOutput(&logs), goliblog.WithCaller(false)))
	synctest.Test(t, func(t *testing.T) {
		logs.entered = make(chan struct{})
		logs.resume = make(chan struct{})
		defer close(logs.resume)

		ctl, _, _ := newHeartbeatTestControl(t, 1)
		require.True(t, ctl.Start())
		waitForSignal(t, logs.entered, "heartbeat warning to block")

		// A mutex wait would prevent synctest from advancing if the lock regresses.
		require.True(t, ctl.lifecycleMu.TryLock(), "heartbeat warning holds lifecycleMu")
		ctl.lifecycleMu.Unlock()
		require.NoError(t, ctl.Close())
	})
	require.Equal(t, 1, strings.Count(logs.String(), "[W] heartbeat timeout\n"))
}

func TestControlHeartbeatPingRenewsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctl, _, _ := newHeartbeatTestControl(t, 1)
		require.True(t, ctl.Start())
		timer := ctl.heartbeatTimer
		for _, delay := range []time.Duration{time.Second - time.Nanosecond, 600 * time.Millisecond, 600 * time.Millisecond} {
			time.Sleep(delay)
			synctest.Wait()
			require.NoError(t, ctl.ctx.Err())
			require.Same(t, timer, ctl.heartbeatTimer)
			ctl.handlePing(&msg.Ping{})
		}
		lastPing := time.Now()
		waitForControlDone(t, ctl)
		require.Equal(t, time.Second, time.Since(lastPing))
	})
}

func TestControlHeartbeatOptionalUntilFirstPing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureHeartbeatLogs(t)
		ctl, _, _ := newHeartbeatTestControl(t, 1)
		ctl.sessionCtx.HeartbeatOptional = true
		require.True(t, ctl.Start())

		time.Sleep(10*time.Second + 300*time.Millisecond)
		synctest.Wait()
		require.NoError(t, ctl.ctx.Err())
		require.NotContains(t, logs.String(), "heartbeat timeout")

		// A client that sends heartbeats is expected to keep sending them.
		ctl.handlePing(&msg.Ping{})
		lastPing := time.Now()
		waitForControlDone(t, ctl)
		require.Equal(t, time.Second, time.Since(lastPing))
		require.Equal(t, 1, strings.Count(logs.String(), "[W] heartbeat timeout\n"))
	})
}

func TestControlHeartbeatTimeoutBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout int64
	}{
		{"zero", 0},
		{"negative", -1},
		{"overflow", math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctl, _, _ := newHeartbeatTestControl(t, tc.timeout)
				require.True(t, ctl.Start())
				require.Equal(t, tc.timeout > 0, ctl.heartbeatTimer != nil)
				time.Sleep(24 * time.Hour)
				synctest.Wait()
				require.NoError(t, ctl.ctx.Err())
				require.NoError(t, ctl.Close())
				ctl.WaitClosed()
			})
		})
	}
}

func TestControlHeartbeatTimerCleanup(t *testing.T) {
	for _, action := range []string{"close before start", "close", "replace", "worker exit"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureHeartbeatLogs(t)
				ctl, conn, _ := newHeartbeatTestControl(t, 1)
				require.Nil(t, ctl.heartbeatTimer)
				if action == "close before start" {
					require.NoError(t, ctl.Close())
					require.False(t, ctl.Start())
				} else {
					require.True(t, ctl.Start())
					synctest.Wait()
					timer := ctl.heartbeatTimer
					require.NotNil(t, timer)
					switch action {
					case "close":
						require.NoError(t, ctl.Close())
					case "replace":
						replacement, _ := newLifecycleTestControl(t, "heartbeat", "heartbeat", newCountingServerMetrics())
						ctl.Replaced(replacement)
					case "worker exit":
						require.NoError(t, conn.Close())
					}
					ctl.WaitClosed()
					require.False(t, timer.Stop(), "heartbeat timer was still active")
				}
				require.Nil(t, ctl.heartbeatTimer)
				time.Sleep(2 * time.Second)
				// A callback already dispatched when Stop ran must also be harmless.
				ctl.checkHeartbeat(time.Second)
				require.NotContains(t, logs.String(), "heartbeat timeout")
			})
		})
	}
}

func TestControlHeartbeatConcurrentPingAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureHeartbeatLogs(t)
		ctl, conn, metrics := newHeartbeatTestControl(t, 1)
		require.True(t, ctl.Start())
		time.Sleep(time.Second - time.Nanosecond)
		ctl.handlePing(&msg.Ping{})
		// Race a second Ping and Close with the original timer's callback.
		time.AfterFunc(time.Nanosecond, func() { ctl.handlePing(&msg.Ping{}) })
		time.AfterFunc(time.Nanosecond, func() { _ = ctl.Close() })
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Nil(t, ctl.heartbeatTimer)
		require.NotContains(t, logs.String(), "heartbeat timeout")
		require.Equal(t, []string{"deadline", "close"}, conn.eventsSnapshot())
		require.Equal(t, int64(1), metrics.newClients())
		require.Equal(t, int64(1), metrics.closedClients())
	})
}

func TestControlHeartbeatRecordPingAllocs(t *testing.T) {
	ctl, _, _ := newHeartbeatTestControl(t, 1)
	require.Zero(t, testing.AllocsPerRun(100, ctl.recordPing))
}

func TestControlStartReplacementRacePairsMetrics(t *testing.T) {
	for range 100 {
		clientRegistry := registry.NewClientRegistry()
		manager := NewControlManager(clientRegistry)
		metrics := newCountingServerMetrics()
		ctl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)
		replacement, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

		mustAddAndActivate(t, manager, ctl)

		startGate := make(chan struct{})
		startedCh := make(chan bool, 1)
		addErrCh := make(chan error, 1)
		go func() {
			<-startGate
			startedCh <- ctl.Start()
		}()
		go func() {
			<-startGate
			addErr := manager.Add(replacement)
			addErrCh <- addErr
		}()
		close(startGate)

		started := <-startedCh
		require.NoError(t, <-addErrCh)
		waitForControlDone(t, ctl)
		if started {
			require.Equal(t, int64(1), metrics.newClients())
			require.Equal(t, int64(1), metrics.closedClients())
		} else {
			require.Equal(t, int64(0), metrics.newClients())
			require.Equal(t, int64(0), metrics.closedClients())
		}
	}
}

func TestControlManagerRejectsStaleActivateAndRemove(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	oldCtl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)
	newCtl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

	mustAddAndActivate(t, manager, oldCtl)
	err := manager.Add(newCtl)
	require.NoError(t, err)
	require.Greater(t, uint64(newCtl.ID()), uint64(oldCtl.ID()))

	active, err := manager.Activate(oldCtl)
	require.NoError(t, err)
	require.False(t, active)
	require.False(t, manager.Remove(oldCtl))

	_, ok := manager.GetByID("same-run")
	require.False(t, ok)
	require.Same(t, newCtl, currentControlForTest(manager, "same-run"))
	info, ok := clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.True(t, info.Online)
	require.Equal(t, uint64(oldCtl.ID()), info.ControlID)

	active, err = manager.Activate(newCtl)
	require.NoError(t, err)
	require.True(t, active)
	info, ok = clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.True(t, info.Online)
	require.Equal(t, uint64(newCtl.ID()), info.ControlID)
}

func TestControlManagerPreservesClientIDConflict(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	first, _ := newLifecycleTestControl(t, "run-one", "shared-client", metrics)
	conflicting, _ := newLifecycleTestControl(t, "run-two", "shared-client", metrics)

	mustAddAndActivate(t, manager, first)
	err := manager.Add(conflicting)
	require.NoError(t, err)
	active, err := manager.Activate(conflicting)
	require.True(t, active)
	require.ErrorContains(t, err, "already online")

	require.True(t, manager.Remove(conflicting))
	info, ok := clientRegistry.GetByKey("shared-client")
	require.True(t, ok)
	require.True(t, info.Online)
	require.Equal(t, "run-one", info.RunID)
}

type blockingRemoteAddrConn struct {
	net.Conn
	entered chan<- struct{}
	resume  <-chan struct{}
}

func (c *blockingRemoteAddrConn) RemoteAddr() net.Addr {
	c.entered <- struct{}{}
	<-c.resume
	return c.Conn.RemoteAddr()
}

type activationResult struct {
	ctl    *Control
	active bool
	err    error
}

// Pause each Activate inside RemoteAddr before it updates the registry.
func blockActivations(t *testing.T, manager *ControlManager, ctls ...*Control) (func(), <-chan activationResult) {
	t.Helper()
	entered := make(chan struct{}, len(ctls))
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	results := make(chan activationResult, len(ctls))
	for _, ctl := range ctls {
		ctl.sessionCtx.Conn.Conn = &blockingRemoteAddrConn{Conn: ctl.sessionCtx.Conn.Conn, entered: entered, resume: resume}
		go func() {
			active, err := manager.Activate(ctl)
			results <- activationResult{ctl, active, err}
		}()
	}
	for range ctls {
		waitForSignal(t, entered, "Activate to reach RemoteAddr")
	}
	return release, results
}

func TestControlManagerConcurrentActivateClientIDConflict(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	controls := make([]*Control, 32)
	for i := range controls {
		ctl, _ := newLifecycleTestControl(t, fmt.Sprintf("run-%d", i), "shared", metrics)
		ctl.sessionCtx.LoginMsg.User = "user"
		require.NoError(t, manager.Add(ctl))
		controls[i] = ctl
	}
	release, results := blockActivations(t, manager, controls...)
	release()

	var winner *Control
	for range controls {
		result := waitForResult(t, results, "competing activation")
		require.True(t, result.active)
		if result.err != nil {
			require.EqualError(t, result.err, "client_id [shared] for user [user] is already online")
			continue
		}
		require.Nil(t, winner, "multiple controls registered the same client")
		winner = result.ctl
	}
	require.NotNil(t, winner)
	info, ok := clientRegistry.GetByKey("user.shared")
	require.True(t, ok)
	require.True(t, info.Online)
	require.Equal(t, winner.RunID(), info.RunID)
	require.Equal(t, uint64(winner.ID()), info.ControlID)
	for _, ctl := range controls {
		if ctl != winner {
			require.True(t, manager.Remove(ctl))
		}
	}
	require.Equal(t, []registry.ClientInfo{info}, clientRegistry.List())
	require.True(t, manager.Remove(winner))
	info, ok = clientRegistry.GetByKey("user.shared")
	require.True(t, ok)
	require.False(t, info.Online)
}

func TestControlManagerActivateAllowsOtherRunAndBlocksClose(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	running, _ := newLifecycleTestControl(t, "running", "other", metrics)
	mustAddAndActivate(t, manager, running)
	require.True(t, running.Start())
	pending, _ := newLifecycleTestControl(t, "pending", "client", metrics)
	require.NoError(t, manager.Add(pending))
	release, activated := blockActivations(t, manager, pending)

	if manager.mu.TryLock() {
		manager.mu.Unlock()
		t.Fatal("Activate did not hold the manager lock during RemoteAddr")
	}
	found := make(chan bool, 1)
	go func() {
		ctl, ok := manager.GetByID(running.RunID())
		found <- ok && ctl == running
	}()
	conn := newCountingCloseConn()
	work := proxy.NewWorkConn(msg.NewConn(conn, msg.NewV1ReadWriter(conn)))
	registered := make(chan error, 1)
	go func() { registered <- manager.RegisterWorkConn(running, work) }()
	require.True(t, waitForResult(t, found, "GetByID for another run"))
	require.NoError(t, waitForResult(t, registered, "RegisterWorkConn for another run"))
	require.Len(t, running.workConnCh, 1)

	// Close is the only writer. A queued writer prevents new readers.
	closed := make(chan error, 1)
	go func() { closed <- manager.Close() }()
	require.Eventually(t, func() bool {
		if !manager.mu.TryRLock() {
			return true
		}
		manager.mu.RUnlock()
		return false
	}, 3*time.Second, time.Millisecond, "Close did not queue for the manager lock")
	select {
	case err := <-closed:
		t.Fatalf("Close returned while Activate was blocked: %v", err)
	default:
	}
	release()
	result := waitForResult(t, activated, "activation")
	require.NoError(t, result.err)
	require.True(t, result.active)
	require.NoError(t, waitForResult(t, closed, "manager shutdown"))
	waitForSignal(t, running.doneCh, "running control shutdown")
	require.Equal(t, int64(1), conn.closeCount.Load())
	require.Nil(t, currentControlForTest(manager, pending.RunID()))
	late, _ := newLifecycleTestControl(t, "late", "late", metrics)
	require.ErrorContains(t, manager.Add(late), "closed")
	active, err := manager.Activate(pending)
	require.NoError(t, err)
	require.False(t, active)
	info, ok := clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.False(t, info.Online)
	require.Empty(t, info.RunID)
	require.Zero(t, info.ControlID)
}

func TestControlManagerConcurrentLifecycle(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	current := make([]*Control, 8)
	for i := range current {
		runID := fmt.Sprintf("run-%d", i)
		ctl, _ := newLifecycleTestControl(t, runID, runID, metrics)
		require.NoError(t, manager.Add(ctl))
		current[i] = ctl
	}

	// Keep replacing live entries before racing shutdown in the final round.
	const rounds = 12
	for round := range rounds {
		closing := round == rounds-1
		next := make([]*Control, len(current))
		for i, old := range current {
			// Race registration on pending controls and routing on running ones.
			if (round+i)%2 == 0 {
				active, err := manager.Activate(old)
				require.NoError(t, err)
				require.True(t, active)
				require.True(t, old.Start())
			}
			next[i], _ = newLifecycleTestControl(t, old.RunID(), old.RunID(), metrics)
		}

		start := make(chan struct{})
		release := sync.OnceFunc(func() { close(start) })
		t.Cleanup(release)
		var wg sync.WaitGroup
		launch := func(f func()) {
			wg.Go(func() {
				<-start
				f()
			})
		}
		for i, old := range current {
			launch(func() {
				if err := manager.Add(next[i]); err != nil {
					if !closing || err.Error() != "control manager is closed" {
						t.Errorf("Add: %v", err)
					}
					return
				}
				next[i].WaitForHandoff()
			})
			launch(func() {
				if manager.Remove(old) {
					_ = old.Close()
				}
			})
			for range 4 {
				launch(func() {
					if _, err := manager.Activate(old); err != nil {
						t.Errorf("Activate: %v", err)
					}
				})
				launch(func() {
					ctl, ok := manager.GetByID(old.RunID())
					if ok && ctl != old {
						t.Error("GetByID returned a pending replacement")
					}
					conn := newCountingCloseConn()
					work := proxy.NewWorkConn(msg.NewConn(conn, msg.NewV1ReadWriter(conn)))
					if err := manager.RegisterWorkConn(old, work); err != nil {
						_ = work.Close()
					}
				})
			}
		}
		if closing {
			launch(func() { _ = manager.Close() })
		}
		release()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		waitForSignal(t, done, "concurrent control operations")
		for _, old := range current {
			waitForSignal(t, old.doneCh, "previous control to finish")
		}
		current = next
	}
	for _, ctl := range current {
		require.Nil(t, currentControlForTest(manager, ctl.RunID()))
	}
	records := clientRegistry.List()
	require.Len(t, records, len(current))
	for _, info := range records {
		require.False(t, info.Online)
		require.Empty(t, info.RunID)
		require.Zero(t, info.ControlID)
	}
}

func TestControlManagerFailedLoginWriteReleasesRunWithoutStarting(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	ctl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)
	replacement, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

	mustAddAndActivate(t, manager, ctl)

	writeErr := errors.New("write failed")
	committed, err := manager.completeLogin(ctl, func() error { return writeErr })
	require.ErrorIs(t, err, writeErr)
	require.False(t, committed)

	err = manager.Add(replacement)
	require.NoError(t, err)
	waitForControlDone(t, ctl)
	require.Same(t, replacement, currentControlForTest(manager, "same-run"))
	require.Equal(t, int64(0), metrics.newClients())
	require.Equal(t, int64(0), metrics.closedClients())
	require.True(t, manager.Remove(replacement))
	info, ok := clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.False(t, info.Online)
	require.Empty(t, info.RunID)
	require.Zero(t, info.ControlID)
	require.False(t, info.DisconnectedAt.IsZero())
	require.NoError(t, replacement.Close())
}

func TestControlManagerCloseWaitsForInFlightLoginRun(t *testing.T) {
	clientRegistry := registry.NewClientRegistry()
	manager := NewControlManager(clientRegistry)
	metrics := newCountingServerMetrics()
	ctl, _ := newLifecycleTestControl(t, "same-run", "client", metrics)

	mustAddAndActivate(t, manager, ctl)

	writeEntered := make(chan struct{})
	resumeWrite := make(chan struct{})
	resume := sync.OnceFunc(func() { close(resumeWrite) })
	t.Cleanup(resume)
	loginDone := make(chan struct {
		committed bool
		err       error
	}, 1)
	go func() {
		committed, loginErr := manager.completeLogin(ctl, func() error {
			close(writeEntered)
			<-resumeWrite
			return nil
		})
		loginDone <- struct {
			committed bool
			err       error
		}{committed: committed, err: loginErr}
	}()
	waitForSignal(t, writeEntered, "LoginResp write")

	closeDone := make(chan error, 1)
	go func() { closeDone <- manager.Close() }()
	waitForManagerClosed(t, manager)
	select {
	case err := <-closeDone:
		t.Fatalf("manager close completed during LoginResp write: %v", err)
	default:
	}

	resume()
	result := <-loginDone
	require.NoError(t, result.err)
	require.True(t, result.committed)
	require.NoError(t, <-closeDone)
	waitForControlDone(t, ctl)
	require.Nil(t, currentControlForTest(manager, "same-run"))
	require.Equal(t, int64(1), metrics.newClients())
	require.Equal(t, int64(1), metrics.closedClients())
	info, ok := clientRegistry.GetByKey("client")
	require.True(t, ok)
	require.False(t, info.Online)
}

func newLifecycleTestControl(
	t *testing.T,
	runID string,
	clientID string,
	serverMetrics *countingServerMetrics,
) (*Control, *deadlineReadConn) {
	t.Helper()
	conn := newDeadlineReadConn()
	msgConn := msg.NewConn(conn, msg.NewV1ReadWriter(conn))
	ctl, err := NewControl(context.Background(), &SessionContext{
		RC:            &controller.ResourceController{},
		PxyManager:    proxy.NewManager(),
		PluginManager: plugin.NewManager(),
		AuthVerifier:  auth.AlwaysPassVerifier,
		Conn:          msgConn,
		LoginMsg: &msg.Login{
			RunID:    runID,
			ClientID: clientID,
		},
		ServerCfg: &v1.ServerConfig{},
	})
	require.NoError(t, err)
	ctl.serverMetrics = serverMetrics
	t.Cleanup(func() { _ = ctl.Close() })
	return ctl, conn
}

func mustAddAndActivate(t *testing.T, manager *ControlManager, ctl *Control) {
	t.Helper()
	require.NoError(t, manager.Add(ctl))
	active, err := manager.Activate(ctl)
	require.NoError(t, err)
	require.True(t, active)
}

func waitForControlDone(t *testing.T, ctl *Control) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		ctl.WaitClosed()
		close(done)
	}()
	waitForSignal(t, done, "control to finish")
}

func currentControlForTest(manager *ControlManager, runID string) *Control {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	entry := manager.ctlsByRunID[runID]
	if entry == nil {
		return nil
	}
	return entry.ctl
}

func currentRunGateForTest(manager *ControlManager, runID string) *sync.Mutex {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	entry := manager.ctlsByRunID[runID]
	if entry == nil {
		return nil
	}
	return entry.runMu
}

func waitForManagerClosed(t *testing.T, manager *ControlManager) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		manager.mu.RLock()
		closed := manager.closed
		manager.mu.RUnlock()
		if closed {
			return
		}
	}
	t.Fatal("timed out waiting for control manager to close")
}

func waitForSignal(t *testing.T, ch <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

type deadlineReadConn struct {
	readStarted chan struct{}
	unblockRead chan struct{}

	readOnce     sync.Once
	unblockOnce  sync.Once
	deadlineOnce sync.Once
	closeOnce    sync.Once

	eventsMu sync.Mutex
	events   []string
}

func newDeadlineReadConn() *deadlineReadConn {
	return &deadlineReadConn{
		readStarted: make(chan struct{}),
		unblockRead: make(chan struct{}),
	}
}

func (c *deadlineReadConn) Read([]byte) (int, error) {
	c.readOnce.Do(func() { close(c.readStarted) })
	<-c.unblockRead
	return 0, os.ErrDeadlineExceeded
}

func (*deadlineReadConn) Write(p []byte) (int, error) { return len(p), nil }

func (c *deadlineReadConn) Close() error {
	c.closeOnce.Do(func() {
		c.recordEvent("close")
		c.unblockOnce.Do(func() { close(c.unblockRead) })
	})
	return nil
}

func (*deadlineReadConn) LocalAddr() net.Addr  { return lifecycleTestAddr("local") }
func (*deadlineReadConn) RemoteAddr() net.Addr { return lifecycleTestAddr("remote") }

func (c *deadlineReadConn) SetDeadline(deadline time.Time) error {
	if err := c.SetReadDeadline(deadline); err != nil {
		return err
	}
	return c.SetWriteDeadline(deadline)
}

func (c *deadlineReadConn) SetReadDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		return nil
	}
	c.deadlineOnce.Do(func() {
		c.recordEvent("deadline")
		c.unblockOnce.Do(func() { close(c.unblockRead) })
	})
	return nil
}

func (*deadlineReadConn) SetWriteDeadline(time.Time) error { return nil }

func (c *deadlineReadConn) recordEvent(event string) {
	c.eventsMu.Lock()
	c.events = append(c.events, event)
	c.eventsMu.Unlock()
}

func (c *deadlineReadConn) eventsSnapshot() []string {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	return append([]string(nil), c.events...)
}

type lifecycleTestAddr string

func (a lifecycleTestAddr) Network() string { return string(a) }
func (a lifecycleTestAddr) String() string  { return string(a) }

type countingServerMetrics struct {
	mu          sync.Mutex
	newCount    int64
	closeCount  int64
	closeEnter  chan struct{}
	closeResume chan struct{}
	closeOnce   sync.Once
}

func newCountingServerMetrics() *countingServerMetrics {
	return &countingServerMetrics{}
}

func (m *countingServerMetrics) NewClient() {
	m.mu.Lock()
	m.newCount++
	m.mu.Unlock()
}

func (m *countingServerMetrics) CloseClient() {
	m.mu.Lock()
	m.closeCount++
	closeEnter := m.closeEnter
	closeResume := m.closeResume
	m.mu.Unlock()
	if closeEnter != nil {
		m.closeOnce.Do(func() { close(closeEnter) })
		<-closeResume
	}
}

func (*countingServerMetrics) NewProxy(string, string, string, string) {}
func (*countingServerMetrics) CloseProxy(string, string)               {}
func (*countingServerMetrics) OpenConnection(string, string)           {}
func (*countingServerMetrics) CloseConnection(string, string)          {}
func (*countingServerMetrics) AddTrafficIn(string, string, int64)      {}
func (*countingServerMetrics) AddTrafficOut(string, string, int64)     {}

func (m *countingServerMetrics) newClients() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.newCount
}

func (m *countingServerMetrics) closedClients() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closeCount
}

type workConnRecorder struct {
	*msg.Conn
	requests atomic.Int64
}

func (r *workConnRecorder) WriteMsg(m msg.Message) error {
	if _, ok := m.(*msg.ReqWorkConn); ok {
		r.requests.Add(1)
	}
	return nil
}

func newPoolTestControl(t *testing.T, size int) (*Control, *workConnRecorder) {
	t.Helper()
	ctl, _ := newLifecycleTestControl(t, "pool", "client", newCountingServerMetrics())
	ctl.poolCount = size
	ctl.workConnCh = make(chan *proxy.WorkConn, size+workConnPoolCapacityOffset)
	ctl.sessionCtx.ServerCfg.UserConnTimeout = 1
	rec := &workConnRecorder{Conn: ctl.sessionCtx.Conn}
	ctl.msgDispatcher = msg.NewDispatcher(rec)
	manager := NewControlManager(registry.NewClientRegistry())
	mustAddAndActivate(t, manager, ctl)
	require.True(t, ctl.Start())
	t.Cleanup(func() {
		_ = ctl.Close()
		ctl.WaitClosed()
	})
	synctest.Wait()
	return ctl, rec
}

func supplyWorkConn(t *testing.T, ctl *Control) {
	t.Helper()
	conn := newDeadlineReadConn()
	wc := proxy.NewWorkConn(msg.NewConn(conn, msg.NewV1ReadWriter(conn)))
	require.NoError(t, ctl.manager.RegisterWorkConn(ctl, wc))
}

func TestWorkConnBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pool, burst = 2, 128
		ctl, rec := newPoolTestControl(t, pool)
		require.Equal(t, pool, int(rec.requests.Load()))
		for range pool {
			supplyWorkConn(t, ctl)
		}
		results := make(chan error, burst)
		for range burst {
			go func() {
				wc, err := ctl.GetWorkConn()
				if wc != nil {
					_ = wc.Close()
				}
				results <- err
			}()
		}
		// Hold all replies until every miss is waiting.
		synctest.Wait()
		require.Equal(t, pool+burst, int(rec.requests.Load()))
		for range burst {
			supplyWorkConn(t, ctl)
		}
		for range burst {
			require.NoError(t, <-results)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Equal(t, pool+burst, int(rec.requests.Load()))
		require.Len(t, ctl.workConnCh, pool)
	})
}

func TestWorkConnRefillAfterLostReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctl, rec := newPoolTestControl(t, 2)
		supplyWorkConn(t, ctl)
		// Use a spare just before the initial check. Its replacement
		// is still in flight when the original deadline passes.
		time.Sleep(900 * time.Millisecond)
		wc, err := ctl.GetWorkConn()
		require.NoError(t, err)
		_ = wc.Close()
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, 3, int(rec.requests.Load()))
		supplyWorkConn(t, ctl)
		// One initial dial never completes. Repair only that gap once.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Equal(t, 4, int(rec.requests.Load()))
		supplyWorkConn(t, ctl)
		require.Len(t, ctl.workConnCh, 2)
	})
}

func TestWorkConnLateInitialBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pool = 2 * workConnPoolCapacityOffset
		ctl, rec := newPoolTestControl(t, pool)
		// All initial replies arrive after the check. Both batches must fit.
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Equal(t, cap(ctl.workConnCh), int(rec.requests.Load()))
		for range cap(ctl.workConnCh) {
			supplyWorkConn(t, ctl)
		}
		for range workConnPoolCapacityOffset {
			wc, err := ctl.GetWorkConn()
			require.NoError(t, err)
			_ = wc.Close()
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Len(t, ctl.workConnCh, pool)
		require.Equal(t, cap(ctl.workConnCh), int(rec.requests.Load()))
	})
}

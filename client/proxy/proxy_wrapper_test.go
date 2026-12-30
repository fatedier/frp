//go:build !frps

package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/client/event"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
	"github.com/fatedier/frp/pkg/util/xlog"
)

type closingWorkProxy struct {
	Proxy
	accepted atomic.Int64
}

func (p *closingWorkProxy) InWorkConn(conn net.Conn, _ *msg.StartWorkConn) {
	p.accepted.Add(1)
	_ = conn.Close()
}

func assertWrapperWorkConnClosed(t *testing.T, pw *Wrapper) {
	t.Helper()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	pw.InWorkConn(conn, &msg.StartWorkConn{})
	_, err := peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestWrapperInWorkConnPhaseSnapshot(t *testing.T) {
	pxy := &closingWorkProxy{}
	pw := &Wrapper{pxy: pxy, xl: xlog.New()}
	for _, phase := range []string{ProxyPhaseNew, ProxyPhaseWaitStart, ProxyPhaseStartErr, ProxyPhaseCheckFailed, ProxyPhaseClosed} {
		pw.Phase = phase
		assertWrapperWorkConnClosed(t, pw)
	}
	require.Zero(t, pxy.accepted.Load(), "inactive proxy received a work connection")
	pw.Phase = ProxyPhaseRunning
	pw.pxy = nil
	assertWrapperWorkConnClosed(t, pw)
	pw.pxy = pxy
	assertWrapperWorkConnClosed(t, pw)
	require.Equal(t, int64(1), pxy.accepted.Load())

	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		<-start
		for range 20000 {
			pw.mu.Lock()
			pw.Phase = ProxyPhaseRunning
			pw.mu.Unlock()
			pw.mu.Lock()
			pw.Phase = ProxyPhaseClosed
			pw.mu.Unlock()
		}
		close(done)
	}()
	close(start)
	for range 10000 {
		assertWrapperWorkConnClosed(t, pw)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("phase writer did not finish")
	}
}

type testPluginLifecycleStats struct {
	created      atomic.Int64
	closed       atomic.Int64
	aliveWorkers atomic.Int64
	failNext     atomic.Int32
}

type testLifecyclePlugin struct {
	stats     *testPluginLifecycleStats
	closeOnce sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func (p *testLifecyclePlugin) Name() string { return "test_lifecycle_plugin" }

func (p *testLifecyclePlugin) Handle(_ context.Context, info *plugin.ConnectionInfo) {
	if info != nil && info.Conn != nil {
		_ = info.Conn.Close()
	}
}

func (p *testLifecyclePlugin) Close() error {
	p.closeOnce.Do(func() {
		p.stats.closed.Add(1)
		close(p.stopCh)
		<-p.doneCh
	})
	return nil
}

type testLifecyclePluginOptions struct {
	Type  string
	Stats *testPluginLifecycleStats
}

func (o *testLifecyclePluginOptions) Complete()                     {}
func (o *testLifecyclePluginOptions) Clone() v1.ClientPluginOptions { return o }

var registerTestLifecyclePluginOnce sync.Once

func ensureTestLifecyclePluginRegistered() {
	registerTestLifecyclePluginOnce.Do(func() {
		plugin.Register("test_lifecycle_plugin", func(_ plugin.PluginContext, opts v1.ClientPluginOptions) (plugin.Plugin, error) {
			ro := opts.(*testLifecyclePluginOptions)
			if ro.Stats.failNext.Add(-1) >= 0 {
				return nil, errors.New("injected plugin create failure")
			}
			p := &testLifecyclePlugin{
				stats:  ro.Stats,
				stopCh: make(chan struct{}),
				doneCh: make(chan struct{}),
			}
			ro.Stats.created.Add(1)
			ro.Stats.aliveWorkers.Add(1)
			go func() {
				defer func() {
					ro.Stats.aliveWorkers.Add(-1)
					close(p.doneCh)
				}()
				<-p.stopCh
			}()
			return p, nil
		})
	})
}

func newHealthCheckPluginProxyConfig(name string, localPort int, pluginOpts v1.TypedClientPluginOptions) *v1.TCPProxyConfig {
	cfg := &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{
			Name: name,
			Type: "tcp",
			ProxyBackend: v1.ProxyBackend{
				LocalIP:   "127.0.0.1",
				LocalPort: localPort,
				Plugin:    pluginOpts,
			},
			HealthCheck: v1.HealthCheckConfig{
				Type:            "tcp",
				TimeoutSeconds:  1,
				MaxFailed:       1,
				IntervalSeconds: 60,
			},
		},
	}
	cfg.Complete()
	return cfg
}

func TestWrapperReusesPluginAcrossHealthCheckRecovery(t *testing.T) {
	t.Run("counting plugin created once and closed once across recovery cycles", func(t *testing.T) {
		ensureTestLifecyclePluginRegistered()
		stats := &testPluginLifecycleStats{}

		origInterval := statusCheckInterval
		statusCheckInterval = 20 * time.Millisecond
		t.Cleanup(func() { statusCheckInterval = origInterval })

		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.Complete()
		proxyCfg := newHealthCheckPluginProxyConfig("reuse-counting", 18081, v1.TypedClientPluginOptions{
			Type: "test_lifecycle_plugin",
			ClientPluginOptions: &testLifecyclePluginOptions{
				Type:  "test_lifecycle_plugin",
				Stats: stats,
			},
		})

		startCh := make(chan struct{}, 16)
		closeCh := make(chan struct{}, 16)
		handler := func(payload any) error {
			switch payload.(type) {
			case *event.StartProxyPayload:
				startCh <- struct{}{}
			case *event.CloseProxyPayload:
				closeCh <- struct{}{}
			}
			return nil
		}

		ctx := xlog.NewContext(t.Context(), xlog.New())
		pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, handler, nil, nil, "")
		require.NotNil(t, pw.monitor)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			pw.checkWorker()
		}()

		const cycles = 5
		for i := range cycles {
			pw.statusNormalCallback()
			select {
			case <-startCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("cycle %d: timed out waiting for StartProxyPayload", i)
			}
			require.NoError(t, pw.SetRunningStatus("127.0.0.1:28081", ""))

			if i < cycles-1 {
				pw.statusFailedCallback()
				select {
				case <-closeCh:
				case <-time.After(3 * time.Second):
					t.Fatalf("cycle %d: timed out waiting for CloseProxyPayload", i)
				}
			}
		}

		require.Equal(t, int64(1), stats.created.Load())
		require.Equal(t, int64(0), stats.closed.Load())
		require.Equal(t, int64(1), stats.aliveWorkers.Load())

		pw.Stop()
		select {
		case <-workerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("checkWorker did not exit after Stop")
		}

		require.Equal(t, int64(1), stats.created.Load())
		require.Equal(t, int64(1), stats.closed.Load())
		require.Equal(t, int64(0), stats.aliveWorkers.Load())
	})

	t.Run("static_file plugin leaks zero http.Server.Serve goroutines", func(t *testing.T) {
		origInterval := statusCheckInterval
		statusCheckInterval = 20 * time.Millisecond
		t.Cleanup(func() { statusCheckInterval = origInterval })

		countStaticFileServeGoroutines := func() int {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			return strings.Count(string(buf[:n]), "created by github.com/fatedier/frp/pkg/plugin/client.NewStaticFilePlugin")
		}

		before := countStaticFileServeGoroutines()

		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.Complete()
		proxyCfg := newHealthCheckPluginProxyConfig("reuse-static", 18082, v1.TypedClientPluginOptions{
			Type: v1.PluginStaticFile,
			ClientPluginOptions: &v1.StaticFilePluginOptions{
				Type:      v1.PluginStaticFile,
				LocalPath: t.TempDir(),
			},
		})

		startCh := make(chan struct{}, 16)
		closeCh := make(chan struct{}, 16)
		handler := func(payload any) error {
			switch payload.(type) {
			case *event.StartProxyPayload:
				startCh <- struct{}{}
			case *event.CloseProxyPayload:
				closeCh <- struct{}{}
			}
			return nil
		}

		ctx := xlog.NewContext(t.Context(), xlog.New())
		pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, handler, nil, nil, "")
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			pw.checkWorker()
		}()

		const cycles = 5
		for i := range cycles {
			pw.statusNormalCallback()
			select {
			case <-startCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("cycle %d: timed out waiting for StartProxyPayload", i)
			}
			require.NoError(t, pw.SetRunningStatus("127.0.0.1:28082", ""))

			if i < cycles-1 {
				pw.statusFailedCallback()
				select {
				case <-closeCh:
				case <-time.After(3 * time.Second):
					t.Fatalf("cycle %d: timed out waiting for CloseProxyPayload", i)
				}
			}
		}

		require.Equal(t, before+1, countStaticFileServeGoroutines())

		pw.Stop()
		select {
		case <-workerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("checkWorker did not exit after Stop")
		}

		require.Eventually(t, func() bool {
			return countStaticFileServeGoroutines() == before
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("initial plugin creation failure can be retried", func(t *testing.T) {
		ensureTestLifecyclePluginRegistered()
		stats := &testPluginLifecycleStats{}
		stats.failNext.Store(1)

		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.Complete()
		proxyCfg := newHealthCheckPluginProxyConfig("retry-create", 18083, v1.TypedClientPluginOptions{
			Type: "test_lifecycle_plugin",
			ClientPluginOptions: &testLifecyclePluginOptions{
				Type:  "test_lifecycle_plugin",
				Stats: stats,
			},
		})

		ctx := xlog.NewContext(t.Context(), xlog.New())
		pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, func(any) error { return nil }, nil, nil, "")
		defer pw.Stop()

		pw.mu.Lock()
		pw.Phase = ProxyPhaseWaitStart
		pw.mu.Unlock()

		err := pw.SetRunningStatus("127.0.0.1:28083", "")
		require.ErrorContains(t, err, "injected plugin create failure")
		require.Equal(t, ProxyPhaseStartErr, pw.GetStatus().Phase)
		require.Equal(t, int64(0), stats.created.Load())

		pw.mu.Lock()
		pw.Phase = ProxyPhaseWaitStart
		pw.mu.Unlock()

		require.NoError(t, pw.SetRunningStatus("127.0.0.1:28083", ""))
		require.Equal(t, ProxyPhaseRunning, pw.GetStatus().Phase)
		require.Equal(t, int64(1), stats.created.Load())
	})
}

func TestWrapperAcceptsSuccessAfterStartTimeoutError(t *testing.T) {
	clientCfg := &v1.ClientCommonConfig{}
	clientCfg.Complete()
	proxyCfg := &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{
			Name: "late-start-success",
			Type: "tcp",
		},
		RemotePort: 18087,
	}

	var closes atomic.Int64
	handler := func(payload any) error {
		if _, ok := payload.(*event.CloseProxyPayload); ok {
			closes.Add(1)
		}
		return nil
	}

	ctx := xlog.NewContext(t.Context(), xlog.New())
	pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, handler, nil, nil, "")
	defer pw.Stop()

	pw.mu.Lock()
	pw.Phase = ProxyPhaseWaitStart
	pw.mu.Unlock()

	err := pw.SetRunningStatus("", "send NewProxy request to plugin error")
	require.ErrorContains(t, err, "send NewProxy request to plugin error")
	require.Equal(t, ProxyPhaseStartErr, pw.GetStatus().Phase)

	err = pw.SetRunningStatus("", "another error")
	require.ErrorContains(t, err, "status not wait start")
	require.Equal(t, ProxyPhaseStartErr, pw.GetStatus().Phase)

	require.NoError(t, pw.SetRunningStatus("127.0.0.1:18087", ""))
	status := pw.GetStatus()
	require.Equal(t, ProxyPhaseRunning, status.Phase)
	require.Equal(t, "127.0.0.1:18087", status.RemoteAddr)
	require.Empty(t, status.Err)
	require.Zero(t, closes.Load())
}

func TestWrapperInWorkConnAndHealthRecoveryNoRace(t *testing.T) {
	ensureTestLifecyclePluginRegistered()
	stats := &testPluginLifecycleStats{}

	clientCfg := &v1.ClientCommonConfig{}
	clientCfg.Complete()
	proxyCfg := newHealthCheckPluginProxyConfig("recovery-race", 18084, v1.TypedClientPluginOptions{
		Type: "test_lifecycle_plugin",
		ClientPluginOptions: &testLifecyclePluginOptions{
			Type:  "test_lifecycle_plugin",
			Stats: stats,
		},
	})

	ctx := xlog.NewContext(t.Context(), xlog.New())
	pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, func(any) error { return nil }, nil, nil, "")
	defer pw.Stop()

	pw.mu.Lock()
	pw.Phase = ProxyPhaseWaitStart
	pw.mu.Unlock()
	require.NoError(t, pw.SetRunningStatus("127.0.0.1:28084", ""))

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stopCh:
				return
			default:
				c1, c2 := net.Pipe()
				pw.InWorkConn(c1, &msg.StartWorkConn{
					ProxyName: "recovery-race",
					SrcAddr:   "127.0.0.1",
					SrcPort:   12345,
					DstAddr:   "127.0.0.1",
					DstPort:   18084,
				})
				_ = c2.Close()
			}
		}
	})

	for range 200 {
		pw.mu.Lock()
		pw.Phase = ProxyPhaseCheckFailed
		pw.mu.Unlock()

		pw.mu.Lock()
		pw.Phase = ProxyPhaseWaitStart
		pw.mu.Unlock()

		require.NoError(t, pw.SetRunningStatus("127.0.0.1:28084", ""))
	}

	close(stopCh)
	wg.Wait()
	require.Equal(t, int64(1), stats.created.Load())
}

func TestWrapperStopAndHealthCallbackNoRace(t *testing.T) {
	t.Run("concurrent Stop and health callbacks", func(t *testing.T) {
		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.Complete()
		proxyCfg := &v1.TCPProxyConfig{
			ProxyBaseConfig: v1.ProxyBaseConfig{
				Name: "stop-health-race",
				Type: "tcp",
			},
			RemotePort: 18085,
		}

		for range 50 {
			ctx := xlog.NewContext(t.Context(), xlog.New())
			pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, func(any) error { return nil }, nil, nil, "")
			workerDone := make(chan struct{})
			go func() {
				defer close(workerDone)
				pw.checkWorker()
			}()

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				pw.statusNormalCallback()
			}()
			go func() {
				defer wg.Done()
				<-start
				pw.statusFailedCallback()
			}()
			go func() {
				defer wg.Done()
				<-start
				pw.Stop()
			}()
			close(start)
			wg.Wait()

			select {
			case <-workerDone:
			case <-time.After(time.Second):
				t.Fatal("checkWorker did not exit after Stop")
			}

			// Late health callbacks after Stop must neither block nor panic.
			pw.statusNormalCallback()
			pw.statusFailedCallback()
			require.Equal(t, ProxyPhaseClosed, pw.GetStatus().Phase)
		}
	})

	t.Run("Stop exits checkWorker promptly without extra events", func(t *testing.T) {
		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.Complete()
		proxyCfg := &v1.TCPProxyConfig{
			ProxyBaseConfig: v1.ProxyBaseConfig{
				Name: "stop-clean-exit",
				Type: "tcp",
			},
			RemotePort: 18086,
		}

		var starts, closes atomic.Int64
		started := make(chan struct{}, 4)
		handler := func(payload any) error {
			switch payload.(type) {
			case *event.StartProxyPayload:
				starts.Add(1)
				started <- struct{}{}
			case *event.CloseProxyPayload:
				closes.Add(1)
			}
			return nil
		}

		ctx := xlog.NewContext(t.Context(), xlog.New())
		pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, handler, nil, nil, "")
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			pw.checkWorker()
		}()

		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for initial StartProxyPayload")
		}
		require.NoError(t, pw.SetRunningStatus("127.0.0.1:28086", ""))

		pw.Stop()
		select {
		case <-workerDone:
		case <-time.After(time.Second):
			t.Fatal("checkWorker did not exit promptly after Stop")
		}

		require.Equal(t, int64(1), starts.Load())
		require.Equal(t, int64(1), closes.Load())
	})
}

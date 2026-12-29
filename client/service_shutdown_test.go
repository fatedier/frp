package client

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/client/configmgmt"
	"github.com/fatedier/frp/client/proxy"
	"github.com/fatedier/frp/client/visitor"
	"github.com/fatedier/frp/pkg/config/source"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
)

type gracefulCloseTestConnector struct {
	conn net.Conn
}

func (*gracefulCloseTestConnector) Connect() (*msg.Conn, error) { return nil, net.ErrClosed }
func (c *gracefulCloseTestConnector) Close() error              { return c.conn.Close() }

func newGracefulCloseTestService() *Service {
	ctx := context.Background()
	common := &v1.ClientCommonConfig{}
	serverConn, clientConn := net.Pipe()
	ctl := &Control{
		ctx: ctx,
		sessionCtx: &SessionContext{
			Common:    common,
			RunID:     "graceful-close-race",
			Conn:      msg.NewConn(clientConn, msg.NewV1ReadWriter(clientConn)),
			Connector: &gracefulCloseTestConnector{conn: serverConn},
		},
		doneCh: make(chan struct{}),
	}
	ctl.pm = proxy.NewManager(ctx, common, nil, nil, nil, "")
	ctl.vm = visitor.NewManager(ctx, "graceful-close-race", common, nil, nil, nil, "")
	return &Service{ctl: ctl, cancel: context.CancelCauseFunc(func(error) {})}
}

type deadlineGateConn struct {
	net.Conn
	closed      atomic.Bool
	onClearRead func()
}

func (c *deadlineGateConn) SetReadDeadline(t time.Time) error {
	err := c.Conn.SetReadDeadline(t)
	if t.IsZero() && c.onClearRead != nil {
		c.onClearRead()
	}
	return err
}

func (c *deadlineGateConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func startFakeLoginPeer(t *testing.T, serverConn net.Conn, runID string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		rw := msg.NewV1ReadWriter(serverConn)
		var login msg.Login
		if err := rw.ReadMsgInto(&login); err != nil {
			return
		}
		if err := rw.WriteMsg(&msg.LoginResp{RunID: runID}); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, serverConn)
	}()
	t.Cleanup(func() {
		_ = serverConn.Close()
		waitLifecycleSignal(t, done)
	})
}

func assertTCPPortFree(t *testing.T, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if ln != nil {
		_ = ln.Close()
	}
	require.NoError(t, err, "expected TCP port %d to be free", port)
}

func TestGracefulCloseAndStopSynchronizeDuration(t *testing.T) {
	for i := range 10000 {
		svr := newGracefulCloseTestService()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			svr.GracefulClose(time.Duration(i))
		}()
		go func() {
			defer wg.Done()
			<-start
			svr.stop()
		}()
		close(start)
		wg.Wait()
	}
}

func TestGracefulCloseDoesNotBlockDuringStop(t *testing.T) {
	const gracefulDuration = 200 * time.Millisecond

	svr := newGracefulCloseTestService()
	svr.GracefulClose(gracefulDuration)
	stopDone := make(chan struct{})
	go func() {
		svr.stop()
		close(stopDone)
	}()
	defer func() {
		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Error("stop did not finish")
		}
	}()

	require.Eventually(t, func() bool {
		svr.ctlMu.RLock()
		defer svr.ctlMu.RUnlock()
		return svr.ctl == nil
	}, time.Second, time.Millisecond, "stop did not detach control")

	select {
	case <-stopDone:
		t.Fatal("stop returned before graceful shutdown duration elapsed")
	default:
	}

	start := time.Now()
	svr.GracefulClose(0)
	_, _ = svr.getProxyStatus("missing")
	require.ErrorIs(t, svr.UpdateAllConfigurer(nil, nil), errServiceStopped)
	if elapsed := time.Since(start); elapsed >= gracefulDuration/2 {
		t.Fatalf("GracefulClose, status check, or update blocked for %v while stop was waiting", elapsed)
	}
}

func TestServiceGracefulClosePreservesFirstDuration(t *testing.T) {
	const firstDuration = 150 * time.Millisecond

	svr := newGracefulCloseTestService()
	svr.GracefulClose(firstDuration)
	svr.Close()
	require.Equal(t, firstDuration, time.Duration(svr.gracefulShutdownDuration.Load()))
}

func TestServiceRejectsLateReconnectAfterStop(t *testing.T) {
	visitorPort := getFreeTCPPort(t)
	cfgSource := source.NewConfigSource()
	require.NoError(t, cfgSource.ReplaceAll(nil, []v1.VisitorConfigurer{
		&v1.STCPVisitorConfig{
			VisitorBaseConfig: v1.VisitorBaseConfig{
				Name:       "late-reconnect-visitor",
				Type:       "stcp",
				BindAddr:   "127.0.0.1",
				BindPort:   visitorPort,
				ServerName: "target",
			},
		},
	}))

	var attempt atomic.Int32
	login2Done := make(chan struct{})
	resumeLogin2 := make(chan struct{})
	resume := sync.OnceFunc(func() { close(resumeLogin2) })
	t.Cleanup(resume)

	var (
		mu         sync.Mutex
		server1    net.Conn
		conn2      *deadlineGateConn
		connector2 *testConnector
	)

	svr, err := NewService(ServiceOptions{
		Common: &v1.ClientCommonConfig{
			LoginFailExit: new(false),
			Transport:     v1.ClientTransportConfig{HeartbeatInterval: -1, HeartbeatTimeout: -1},
		},
		ConfigSourceAggregator: source.NewAggregator(cfgSource),
		ConnectorCreator: func(context.Context, *v1.ClientCommonConfig) Connector {
			n := attempt.Add(1)
			clientConn, serverConn := net.Pipe()
			startFakeLoginPeer(t, serverConn, "run-"+strconv.Itoa(int(n)))
			if n == 1 {
				mu.Lock()
				server1 = serverConn
				mu.Unlock()
				return &testConnector{conn: clientConn}
			}
			once := sync.OnceFunc(func() {
				close(login2Done)
				<-resumeLogin2
			})
			gated := &deadlineGateConn{Conn: clientConn, onClearRead: once}
			connector := &testConnector{conn: gated}
			mu.Lock()
			conn2 = gated
			connector2 = connector
			mu.Unlock()
			return connector
		},
	})
	require.NoError(t, err)

	ctx := t.Context()
	runDone := make(chan struct{})
	var runErr error
	go func() {
		runErr = svr.Run(ctx)
		close(runDone)
	}()

	var ctl1 *Control
	require.Eventually(t, func() bool {
		svr.ctlMu.RLock()
		ctl1 = svr.ctl
		svr.ctlMu.RUnlock()
		return ctl1 != nil
	}, 3*time.Second, time.Millisecond, "initial login did not publish control")

	// Drop the first session so keepControllerWorking enters reconnect attempt 2.
	mu.Lock()
	s1 := server1
	mu.Unlock()
	require.NoError(t, s1.Close())
	waitLifecycleSignal(t, ctl1.Done())

	// Wait until reconnect attempt 2 has finished login and is paused before reloadMu.
	waitLifecycleSignal(t, login2Done)

	// Stop must finish promptly without waiting for the paused reconnect goroutine.
	svr.Close()
	waitLifecycleSignal(t, runDone)
	require.NoError(t, runErr)

	// Allow the late reconnect to proceed and verify it cleans up without publishing.
	resume()
	mu.Lock()
	c2 := conn2
	cn2 := connector2
	mu.Unlock()
	require.Eventually(t, func() bool {
		return c2.closed.Load() && cn2.closed.Load()
	}, 3*time.Second, time.Millisecond, "late reconnect session was not closed")

	svr.ctlMu.RLock()
	published := svr.ctl
	svr.ctlMu.RUnlock()
	require.Nil(t, published, "late reconnect published a control after stop")
	assertTCPPortFree(t, visitorPort)
}

func TestServiceStopClosesControlPublishedJustBeforeStop(t *testing.T) {
	visitorPort := getFreeTCPPort(t)
	handoffProxy := &handoffProxyConfig{
		TCPProxyConfig: &v1.TCPProxyConfig{
			ProxyBaseConfig: v1.ProxyBaseConfig{Name: "handoff-stop-proxy", Type: "tcp"},
			RemotePort:      18010,
		},
		started: make(chan struct{}),
		resume:  make(chan struct{}),
	}
	resumeHandoff := sync.OnceFunc(func() { close(handoffProxy.resume) })
	t.Cleanup(resumeHandoff)

	var attempt atomic.Int32
	var (
		mu         sync.Mutex
		server1    net.Conn
		conn2      *deadlineGateConn
		connector2 *testConnector
	)

	svr, err := NewService(ServiceOptions{
		Common: &v1.ClientCommonConfig{
			LoginFailExit: new(false),
			Transport:     v1.ClientTransportConfig{HeartbeatInterval: -1, HeartbeatTimeout: -1},
		},
		ConfigSourceAggregator: source.NewAggregator(source.NewConfigSource()),
		ConnectorCreator: func(context.Context, *v1.ClientCommonConfig) Connector {
			n := attempt.Add(1)
			clientConn, serverConn := net.Pipe()
			startFakeLoginPeer(t, serverConn, "handoff-"+strconv.Itoa(int(n)))
			if n == 1 {
				mu.Lock()
				server1 = serverConn
				mu.Unlock()
				return &testConnector{conn: clientConn}
			}
			tracked := &deadlineGateConn{Conn: clientConn}
			connector := &testConnector{conn: tracked}
			mu.Lock()
			conn2 = tracked
			connector2 = connector
			mu.Unlock()
			return connector
		},
	})
	require.NoError(t, err)

	ctx := t.Context()
	runDone := make(chan struct{})
	var runErr error
	go func() {
		runErr = svr.Run(ctx)
		close(runDone)
	}()

	var ctl1 *Control
	require.Eventually(t, func() bool {
		svr.ctlMu.RLock()
		ctl1 = svr.ctl
		svr.ctlMu.RUnlock()
		return ctl1 != nil
	}, 3*time.Second, time.Millisecond)

	// Install the handoff proxy and visitor for the next reconnect, then drop ctl1.
	svr.cfgMu.Lock()
	svr.proxyCfgs = []v1.ProxyConfigurer{handoffProxy}
	svr.visitorCfgs = []v1.VisitorConfigurer{
		&v1.STCPVisitorConfig{
			VisitorBaseConfig: v1.VisitorBaseConfig{
				Name:       "handoff-stop-visitor",
				Type:       "stcp",
				BindAddr:   "127.0.0.1",
				BindPort:   visitorPort,
				ServerName: "target",
			},
		},
	}
	svr.cfgMu.Unlock()

	mu.Lock()
	s1 := server1
	mu.Unlock()
	require.NoError(t, s1.Close())
	waitLifecycleSignal(t, ctl1.Done())

	// Wait until reconnect attempt 2 holds reloadMu and is inside ctl.Run.
	waitLifecycleSignal(t, handoffProxy.started)

	// Request shutdown while loginFunc is publishing ctl2; stop must wait for reloadMu.
	svr.Close()
	select {
	case <-runDone:
		t.Fatal("Run exited while control publication still held reloadMu")
	case <-time.After(20 * time.Millisecond):
	}

	// Let loginFunc finish publishing ctl2; stop must then close ctl2 cleanly.
	resumeHandoff()
	waitLifecycleSignal(t, runDone)
	require.NoError(t, runErr)

	mu.Lock()
	c2 := conn2
	cn2 := connector2
	mu.Unlock()
	require.True(t, c2.closed.Load(), "newly published control conn was not closed by stop")
	require.True(t, cn2.closed.Load(), "newly published control connector was not closed by stop")

	svr.ctlMu.RLock()
	published := svr.ctl
	svr.ctlMu.RUnlock()
	require.Nil(t, published)
	assertTCPPortFree(t, visitorPort)
}

func TestServiceConcurrentReconnectAndStopWithVnetController(t *testing.T) {
	for range 20 {
		svr, err := NewService(ServiceOptions{
			Common: &v1.ClientCommonConfig{
				LoginFailExit: new(false),
				Transport:     v1.ClientTransportConfig{HeartbeatInterval: -1, HeartbeatTimeout: -1},
				VirtualNet:    v1.VirtualNetConfig{Address: "10.0.0.1/24"},
			},
			ConfigSourceAggregator: source.NewAggregator(source.NewConfigSource()),
			ConnectorCreator: func(context.Context, *v1.ClientCommonConfig) Connector {
				clientConn, serverConn := net.Pipe()
				startFakeLoginPeer(t, serverConn, "vnet-race")
				return &testConnector{conn: clientConn}
			},
		})
		require.NoError(t, err)
		require.NotNil(t, svr.vnetController)

		svr.ctx, svr.cancel = context.WithCancelCause(context.Background())
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			svr.loopLoginUntilSuccess(time.Second, false)
		}()
		go func() {
			defer wg.Done()
			<-start
			svr.cancel(nil)
			svr.stop()
		}()
		go func() {
			defer wg.Done()
			<-start
			svr.stop()
		}()
		close(start)
		wg.Wait()

		svr.ctlMu.RLock()
		ctl := svr.ctl
		svr.ctlMu.RUnlock()
		require.Nil(t, ctl)
		require.NotNil(t, svr.vnetController, "vnetController must stay immutable after stop")
	}
}

func TestKeepControllerWorkingExitsOnContextCancel(t *testing.T) {
	t.Run("initial control never closes", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		svr := &Service{
			ctx:    ctx,
			cancel: cancel,
			ctl:    &Control{doneCh: make(chan struct{})},
		}
		done := make(chan struct{})
		go func() {
			svr.keepControllerWorking()
			close(done)
		}()

		cancel(nil)
		waitLifecycleSignal(t, done)
	})

	t.Run("reconnected control never closes", func(t *testing.T) {
		svr := newReloadTestService(t, nil)
		svr.loopLoginUntilSuccess(time.Second, true)
		closedCtl := svr.ctl
		require.NotNil(t, closedCtl)
		require.NoError(t, closedCtl.Close())
		waitLifecycleSignal(t, closedCtl.Done())

		done := make(chan struct{})
		go func() {
			svr.keepControllerWorking()
			close(done)
		}()

		require.Eventually(t, func() bool {
			svr.ctlMu.RLock()
			defer svr.ctlMu.RUnlock()
			return svr.ctl != nil && svr.ctl != closedCtl
		}, 3*time.Second, time.Millisecond, "keepControllerWorking did not establish replacement control")

		// Cancel svr.ctx without closing the replacement control's doneCh.
		svr.cancel(nil)
		waitLifecycleSignal(t, done)
	})
}

func TestServiceUpdatesRejectedAfterStop(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "frpc.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("serverAddr = \"127.0.0.1\"\n"), 0o600))

	storeSource, err := source.NewStoreSource(source.StoreSourceConfig{
		Path: filepath.Join(tmpDir, "store.json"),
	})
	require.NoError(t, err)
	agg := source.NewAggregator(source.NewConfigSource())
	agg.SetStoreSource(storeSource)

	svr, err := NewService(ServiceOptions{
		Common:                 &v1.ClientCommonConfig{},
		ConfigFilePath:         cfgPath,
		ConfigSourceAggregator: agg,
	})
	require.NoError(t, err)
	svr.stop()

	proxyCfg := &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{Name: "after-stop", Type: "tcp"},
	}

	require.ErrorIs(t, svr.UpdateAllConfigurer([]v1.ProxyConfigurer{proxyCfg}, nil), errServiceStopped)
	require.ErrorIs(t, svr.UpdateConfigSource(svr.common, []v1.ProxyConfigurer{proxyCfg}, nil), errServiceStopped)
	require.ErrorIs(t, svr.reloadConfigFromSources(), errServiceStopped)

	mgr := &serviceConfigManager{svr: svr}
	require.ErrorIs(t, mgr.ReloadFromFile(true), configmgmt.ErrApplyConfig)
	_, err = mgr.CreateStoreProxy(proxyCfg)
	require.Error(t, err)
	require.True(t, errors.Is(err, configmgmt.ErrApplyConfig))
	require.Nil(t, storeSource.GetProxy("after-stop"))

	svr.cfgMu.RLock()
	require.Empty(t, svr.proxyCfgs)
	svr.cfgMu.RUnlock()
}

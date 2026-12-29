package ports

import (
	"fmt"
	"math"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/fatedier/frp/pkg/config/types"
)

func TestManagerAllowPorts(t *testing.T) {
	pm := NewManager("tcp", "127.0.0.1", []types.PortsRange{
		{Single: 80},
		{Start: 62, End: 64},
		{Start: 63, End: 65},
		{Start: 91, End: 90},
		{Start: math.MinInt, End: 2},
		{Start: MaxPort - 1, End: math.MaxInt},
		{Single: -1},
		{Single: MaxPort + 1},
		{},
	})
	defer pm.Close()
	pm.probeFn = func(int) bool { return true }

	for _, p := range []int{math.MinInt, -1, 3, 61, 66, 90, 91, MaxPort - 2, MaxPort + 1, math.MaxInt} {
		pm.Release(p)
		_, err := pm.Acquire("invalid", p)
		require.ErrorIs(t, err, ErrPortNotAllowed, "port %d", p)
	}
	for _, p := range []int{MinPort, 2, 62, 63, 64, 65, 80, MaxPort - 1, MaxPort} {
		got, err := pm.Acquire("valid", p)
		require.NoError(t, err)
		require.Equal(t, p, got)
		_, err = pm.Acquire("other", p)
		require.ErrorIs(t, err, ErrPortAlreadyUsed)
	}
	_, err := pm.Acquire("random", 0)
	require.ErrorIs(t, err, ErrNoAvailablePort)
	require.Equal(t, portSet{}, pm.free)

	invalid := NewManager("tcp", "127.0.0.1", []types.PortsRange{{Start: 80, End: 79}})
	defer invalid.Close()
	_, err = invalid.Acquire("random", 0)
	require.ErrorIs(t, err, ErrNoAvailablePort)
}

func TestManagerRandomPortRange(t *testing.T) {
	pm := NewManager("tcp", "127.0.0.1", nil)
	defer pm.Close()
	pm.probeFn = func(int) bool { return true }

	got, err := pm.Acquire("default", 0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, got, 1024)
	pm.Release(got)

	// Leave only privileged ports free, then add one eligible bit at each end.
	clear(pm.free[1024/64:])
	_, err = pm.Acquire("random", 0)
	require.ErrorIs(t, err, ErrNoAvailablePort)
	for _, p := range []int{1024, MaxPort} {
		pm.free.set(p)
		got, err := pm.Acquire("random", 0)
		require.NoError(t, err)
		require.Equal(t, p, got)
	}

	got, err = pm.Acquire("explicit", 80)
	require.NoError(t, err)
	require.Equal(t, 80, got)
	pm.Release(got)
	got, err = pm.Acquire("explicit", 0)
	require.NoError(t, err)
	require.Equal(t, 80, got)

	configured := NewManager("tcp", "127.0.0.1", []types.PortsRange{{Single: 80}})
	defer configured.Close()
	configured.probeFn = func(int) bool { return true }
	got, err = configured.Acquire("random", 0)
	require.NoError(t, err)
	require.Equal(t, 80, got)
}

func TestManagerRandomProbeLimit(t *testing.T) {
	const first = 2047
	for _, tc := range []struct {
		name     string
		count    int
		reserved bool
		want     int
	}{
		{"small range", 3, false, 3},
		{"large range", 10, false, 5},
		{"failed reservation", 2, true, 2},
		{"reservation plus random probes", 10, true, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pm := NewManager("tcp", "127.0.0.1", []types.PortsRange{{Start: first, End: first + tc.count - 1}})
			defer pm.Close()
			var probes []int
			available := tc.reserved
			pm.probeFn = func(p int) bool {
				probes = append(probes, p)
				return available
			}
			if tc.reserved {
				_, err := pm.Acquire("proxy", first)
				require.NoError(t, err)
				pm.Release(first)
				probes = nil
				available = false
			}

			_, err := pm.Acquire("proxy", 0)
			require.ErrorIs(t, err, ErrNoAvailablePort)
			require.Len(t, probes, tc.want)
			if tc.reserved {
				require.Equal(t, first, probes[0])
				require.Equal(t, first, pm.reservedPorts["proxy"].Port)
			}
			for i, p := range probes {
				require.NotContains(t, probes[:i], p)
			}
		})
	}
}

func TestManagerProbeFailureRollback(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			port, closePort := listenOnLoopback(t, network)
			defer closePort()
			pm := NewManager(network, "127.0.0.1", []types.PortsRange{{Single: port}})
			defer pm.Close()

			_, err := pm.Acquire("blocked", port)
			require.ErrorIs(t, err, ErrPortUnAvailable)
			require.Empty(t, pm.usedPorts)
			require.Empty(t, pm.reservedPorts)
			require.True(t, pm.free.has(port))

			require.NoError(t, closePort())
			got, err := pm.Acquire("retry", port)
			require.NoError(t, err)
			require.Equal(t, port, got)
		})
	}
}

func TestManagerProbeOutsideLock(t *testing.T) {
	const port = 2048
	pm := NewManager("tcp", "127.0.0.1", []types.PortsRange{{Single: port}})
	defer pm.Close()
	entered := make(chan struct{})
	resume := make(chan struct{}, 1)
	defer close(resume)
	pm.probeFn = func(int) bool {
		close(entered)
		<-resume
		return true
	}
	done := make(chan error, 1)
	go func() {
		_, err := pm.Acquire("first", 0)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("probe did not start")
	}

	require.True(t, pm.mu.TryLock(), "probe holds the manager lock")
	pm.mu.Unlock()
	pm.Release(port)
	require.Empty(t, pm.usedPorts)
	require.False(t, pm.free.has(port))
	_, err := pm.Acquire("other", port)
	require.ErrorIs(t, err, ErrPortAlreadyUsed)
	_, err = pm.Acquire("random", 0)
	require.ErrorIs(t, err, ErrNoAvailablePort)

	resume <- struct{}{}
	require.NoError(t, <-done)
	require.False(t, pm.free.has(port))
	require.Equal(t, "first", pm.usedPorts[port].ProxyName)
}

func TestManagerConcurrentAcquireRelease(t *testing.T) {
	const first, last = 2044, 2051
	pm := NewManager("tcp", "127.0.0.1", []types.PortsRange{{Start: first, End: last}})
	defer pm.Close()
	pm.probeFn = func(int) bool { return true }

	var held sync.Map
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := range 16 {
		wg.Go(func() {
			<-start
			requested := 0
			if worker%2 == 0 {
				requested = first
			}
			for i := range 100 {
				port, err := pm.Acquire(fmt.Sprintf("%d-%d", worker, i), requested)
				if (requested == first && err == ErrPortAlreadyUsed) || (requested == 0 && err == ErrNoAvailablePort) {
					continue
				}
				if err != nil || port < first || port > last || (requested != 0 && port != requested) {
					t.Errorf("Acquire(%d) returned %d, %v", requested, port, err)
					return
				}
				if _, duplicate := held.LoadOrStore(port, true); duplicate {
					t.Errorf("port %d acquired twice", port)
					return
				}
				runtime.Gosched()
				held.Delete(port)
				pm.Release(port)
			}
		})
	}
	close(start)
	wg.Wait()
	require.Empty(t, pm.usedPorts)
	require.Equal(t, pm.allowed, pm.free)
}

func TestManagerClose(t *testing.T) {
	var zero Manager
	zero.Close()
	zero.Close()

	pm := NewManager("tcp", "127.0.0.1", []types.PortsRange{{Single: 2048}})
	defer pm.Close()
	pm.probeFn = func(int) bool { return true }
	port, err := pm.Acquire("proxy", 0)
	require.NoError(t, err)
	pm.Close()
	pm.Close()
	select {
	case <-pm.doneCh:
	default:
		t.Fatal("cleanup worker still running after Close")
	}

	pm.Release(port)
	got, err := pm.Acquire("proxy", 0)
	require.NoError(t, err)
	require.Equal(t, port, got)
	pm.Release(got)
}

func TestManagerDoesNotReuseReservedPortWhileAcquired(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			port, closePort := listenOnLoopback(t, network)
			defer closePort()
			alternate, closeAlternate := listenOnLoopback(t, network)
			defer closeAlternate()
			require.NoError(t, closePort())
			require.NoError(t, closeAlternate())
			pm := NewManager(network, "127.0.0.1", []types.PortsRange{{Single: port}, {Single: alternate}})
			defer pm.Close()

			_, err := pm.Acquire("first", port)
			require.NoError(t, err)
			pm.Release(port)

			_, err = pm.Acquire("other", alternate)
			require.NoError(t, err)
			got, err := pm.Acquire("first", 0)
			require.NoError(t, err)
			require.Equal(t, port, got)
			pm.Release(port)

			_, err = pm.Acquire("second", port)
			require.NoError(t, err)
			// The second proxy owns the port, even before it starts listening.
			_, err = pm.Acquire("first", 0)
			require.ErrorIs(t, err, ErrNoAvailablePort)

			pm.Release(alternate)
			got, err = pm.Acquire("first", 0)
			require.NoError(t, err)
			require.Equal(t, alternate, got)
			_, err = pm.Acquire("third", port)
			require.ErrorIs(t, err, ErrPortAlreadyUsed)
		})
	}
}

func TestManagerUsesClockForPortTimestamps(t *testing.T) {
	require := require.New(t)

	port := freeTCPPort(t)
	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	pm := newManagerWithClock("tcp", "127.0.0.1", []types.PortsRange{{Single: port}}, clk)
	defer pm.Close()

	realPort, err := pm.Acquire("proxy", port)
	require.NoError(err)
	require.Equal(port, realPort)
	require.Equal(start, pm.usedPorts[port].UpdateTime)

	releasedAt := start.Add(time.Minute)
	clk.SetTime(releasedAt)
	pm.Release(port)

	require.Equal(releasedAt, pm.reservedPorts["proxy"].UpdateTime)
}

func TestManagerCleanReservedPortsWorkerUsesClockTicker(t *testing.T) {
	require := require.New(t)

	port := freeTCPPort(t)
	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	pm := newManagerWithClock("tcp", "127.0.0.1", []types.PortsRange{{Single: port}}, clk)
	defer pm.Close()

	realPort, err := pm.Acquire("proxy", port)
	require.NoError(err)
	require.Equal(port, realPort)
	pm.Release(port)
	require.True(pm.hasReservedPort("proxy"))

	require.Eventually(clk.HasWaiters, time.Second, time.Millisecond)
	clk.Step(24 * time.Hour)
	pm.cleanReservedPortsOnce()
	require.True(pm.hasReservedPort("proxy"))
	realPort, err = pm.Acquire("proxy", 0)
	require.NoError(err)
	require.Equal(port, realPort)
	pm.Release(port)
	clk.Step(MaxPortReservedDuration + CleanReservedPortsInterval + time.Minute)

	require.Eventually(func() bool {
		return !pm.hasReservedPort("proxy")
	}, time.Second, time.Millisecond)
}

func (pm *Manager) hasReservedPort(name string) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	_, ok := pm.reservedPorts[name]
	return ok
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	port, closePort := listenOnLoopback(t, "tcp")
	require.NoError(t, closePort())
	return port
}

func listenOnLoopback(t *testing.T, network string) (int, func() error) {
	t.Helper()
	if network == "udp" {
		conn, err := net.ListenPacket(network, "127.0.0.1:0")
		require.NoError(t, err)
		return conn.LocalAddr().(*net.UDPAddr).Port, conn.Close
	}

	listener, err := net.Listen(network, "127.0.0.1:0")
	require.NoError(t, err)
	return listener.Addr().(*net.TCPAddr).Port, listener.Close
}

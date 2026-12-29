package mem

import (
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestServerMetricsUsesClockForProxyTimestamps(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	metrics := newServerMetricsWithClock(clk)

	metrics.NewProxy("proxy", "tcp", "user", "client-id")
	require.Equal(start, metrics.info.ProxyStatistics["proxy"].LastStartTime)

	closedAt := start.Add(time.Minute)
	clk.SetTime(closedAt)
	metrics.CloseProxy("proxy", "tcp")
	require.Equal(closedAt, metrics.info.ProxyStatistics["proxy"].LastCloseTime)

	stats := metrics.GetProxyByName("proxy")
	require.Equal(start.Format("01-02 15:04:05"), stats.LastStartTime)
	require.Equal(closedAt.Format("01-02 15:04:05"), stats.LastCloseTime)
	require.Equal(start.Unix(), stats.LastStartAt)
	require.Equal(closedAt.Unix(), stats.LastCloseAt)
}

func TestServerMetricsClearUselessInfoUsesClock(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start.Add(25 * time.Hour))
	metrics := newServerMetricsWithClock(clk)
	metrics.info.ProxyStatistics["proxy"] = &ProxyStatistics{
		Name:          "proxy",
		LastStartTime: start.Add(-time.Hour),
		LastCloseTime: start,
	}

	count, total := metrics.clearUselessInfo(24 * time.Hour)

	require.Equal(1, count)
	require.Equal(1, total)
	require.Empty(metrics.info.ProxyStatistics)
}

func TestServerMetricsClearOfflineProxiesPreservesLegacyTotal(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start.Add(time.Minute))
	metrics := newServerMetricsWithClock(clk)
	metrics.info.ProxyStatistics["offline"] = &ProxyStatistics{
		Name:          "offline",
		LastStartTime: start.Add(-time.Hour),
		LastCloseTime: start,
	}
	metrics.info.ProxyStatistics["online"] = &ProxyStatistics{
		Name:          "online",
		LastStartTime: start,
	}

	cleared, total := metrics.ClearOfflineProxies()

	require.Equal(1, cleared)
	require.Equal(2, total)
	require.False(metrics.hasProxyStatistics("offline"))
	require.True(metrics.hasProxyStatistics("online"))
}

func TestServerMetricsPruneOfflineProxiesReportsTotalStats(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start.Add(time.Minute))
	metrics := newServerMetricsWithClock(clk)
	metrics.info.ProxyStatistics["offline"] = &ProxyStatistics{
		Name:          "offline",
		LastStartTime: start.Add(-time.Hour),
		LastCloseTime: start,
	}
	metrics.info.ProxyStatistics["online"] = &ProxyStatistics{
		Name:          "online",
		LastStartTime: start,
	}
	metrics.info.ProxyStatistics["restarted"] = &ProxyStatistics{
		Name:          "restarted",
		LastStartTime: start.Add(30 * time.Second),
		LastCloseTime: start,
	}
	metrics.info.ProxyStatistics["same-time"] = &ProxyStatistics{
		Name:          "same-time",
		LastStartTime: start,
		LastCloseTime: start,
	}

	cleared, total := metrics.PruneOfflineProxies()

	require.Equal(1, cleared)
	require.Equal(4, total)
	require.False(metrics.hasProxyStatistics("offline"))
	require.True(metrics.hasProxyStatistics("online"))
	require.True(metrics.hasProxyStatistics("restarted"))
	require.True(metrics.hasProxyStatistics("same-time"))

	cleared, total = metrics.PruneOfflineProxies()
	require.Equal(0, cleared)
	require.Equal(3, total)
}

func TestServerMetricsRunUsesClockTicker(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	metrics := newServerMetricsWithClock(clk)
	metrics.info.ProxyStatistics["proxy"] = &ProxyStatistics{
		Name:          "proxy",
		LastStartTime: start.Add(-time.Hour),
		LastCloseTime: start,
	}

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		metrics.runUntil(stopCh)
	}()
	t.Cleanup(func() {
		close(stopCh)
		<-done
	})

	require.Eventually(clk.HasWaiters, time.Second, time.Millisecond)
	clk.Step(8 * 24 * time.Hour)

	require.Eventually(func() bool {
		return !metrics.hasProxyStatistics("proxy")
	}, time.Second, time.Millisecond)
}

func (m *serverMetrics) hasProxyStatistics(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	_, ok := m.info.ProxyStatistics[name]
	return ok
}

func TestServerMetricsStartOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := clocktesting.NewFakeClock(time.Now())
		m := newServerMetricsWithClock(clk)
		stop := make(chan struct{})
		defer close(stop)
		m.stopCh = stop
		original := sm
		sm = m
		defer func() { sm = original }()

		synctest.Wait()
		require.Zero(t, clk.Waiters())
		for range 8 {
			go Start()
		}
		synctest.Wait()
		require.Equal(t, 1, clk.Waiters())
	})
}

func TestServerMetricsGetAllProxies(t *testing.T) {
	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	m := newServerMetricsWithClock(clk)
	require.Empty(t, m.GetAllProxies())
	m.NewProxy("one", "tcp", "alice", "a")
	m.NewProxy("two", "http", "bob", "b")
	m.OpenConnection("one", "tcp")
	m.AddTrafficIn("one", "tcp", 10)
	m.AddTrafficOut("one", "tcp", 20)
	clk.Step(time.Minute)
	m.CloseProxy("two", "http")
	require.Equal(t, 2, m.peakProxyStatsLen)

	one := &ProxyStats{
		Name: "one", Type: "tcp", User: "alice", ClientID: "a",
		LastStartTime: "05-08 12:30:00", LastStartAt: start.Unix(),
		TodayTrafficIn: 10, TodayTrafficOut: 20, CurConns: 1,
	}
	two := &ProxyStats{
		Name: "two", Type: "http", User: "bob", ClientID: "b",
		LastStartTime: "05-08 12:30:00", LastStartAt: start.Unix(),
		LastCloseTime: "05-08 12:31:00", LastCloseAt: clk.Now().Unix(),
	}
	require.ElementsMatch(t, []*ProxyStats{one, two}, m.GetAllProxies())
	require.Equal(t, []*ProxyStats{one}, m.GetProxiesByType("tcp"))
	require.Empty(t, m.GetProxiesByType(""))
	require.Equal(t, two, m.GetProxiesByTypeAndName("http", "two"))
	require.Nil(t, m.GetProxiesByTypeAndName("tcp", "two"))
	require.Nil(t, m.GetProxyByName("missing"))
	require.Nil(t, m.GetProxyTraffic("missing"))
}

func TestServerMetricsProxyTypeChange(t *testing.T) {
	require := require.New(t)

	m := newServerMetrics()
	m.NewProxy("proxy", "tcp", "user", "client")
	m.OpenConnection("proxy", "tcp")
	m.CloseProxy("proxy", "tcp")
	m.NewProxy("proxy", "http", "user", "client")

	// The tcp connection outlives the tcp proxy.
	m.AddTrafficIn("proxy", "tcp", 10)
	m.AddTrafficOut("proxy", "tcp", 20)
	m.CloseConnection("proxy", "tcp")

	stats := m.GetProxyByName("proxy")
	require.Equal("http", stats.Type)
	require.Zero(stats.CurConns)
	require.Zero(stats.TodayTrafficIn)
	require.Zero(stats.TodayTrafficOut)

	server := m.GetServer()
	require.Zero(server.CurConns)
	require.EqualValues(10, server.TotalTrafficIn)
	require.EqualValues(20, server.TotalTrafficOut)

	m.OpenConnection("proxy", "http")
	require.EqualValues(1, m.GetProxyByName("proxy").CurConns)
}

func TestServerMetricsConcurrentAccess(t *testing.T) {
	m := newServerMetrics()
	m.NewProxy("proxy", "tcp", "user", "client")
	const writers, iterations = 4, 200
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range iterations {
				m.OpenConnection("proxy", "tcp")
				m.AddTrafficIn("proxy", "tcp", 1)
				m.AddTrafficOut("proxy", "tcp", 2)
				m.CloseConnection("proxy", "tcp")
			}
		})
	}
	wg.Go(func() {
		for i := range iterations {
			m.CloseProxy("proxy", "tcp")
			m.NewProxy("proxy", "tcp", "user", strconv.Itoa(i))
			m.NewProxy("other", "http", "other", "client")
			m.CloseProxy("other", "http")
		}
	})
	wg.Go(func() {
		for range iterations {
			m.GetAllProxies()
			m.GetProxiesByType("tcp")
			m.GetServer()
			m.GetProxyByName("proxy")
			m.GetProxiesByTypeAndName("tcp", "proxy")
			m.GetProxyTraffic("proxy")
		}
	})
	wg.Wait()

	server := m.GetServer()
	require.EqualValues(t, writers*iterations, server.TotalTrafficIn)
	require.EqualValues(t, writers*iterations*2, server.TotalTrafficOut)
	require.Zero(t, server.CurConns)
	require.Equal(t, map[string]int64{"tcp": 1, "http": 0}, server.ProxyTypeCounts)
	proxy := m.GetProxyByName("proxy")
	require.Equal(t, server.TotalTrafficIn, proxy.TodayTrafficIn)
	require.Equal(t, server.TotalTrafficOut, proxy.TodayTrafficOut)
	require.Zero(t, proxy.CurConns)
}

func TestServerMetricsShrinkProxyStatistics(t *testing.T) {
	for _, tt := range []struct {
		name      string
		peak      int
		remaining int
		shrink    bool
	}{
		{"quarter", 1024, 256, true},
		{"above quarter", 1024, 257, false},
		{"below threshold", 1023, 255, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := clocktesting.NewFakeClock(time.Now())
			m := newServerMetricsWithClock(clk)
			original := m.info.ProxyStatistics
			for i := range tt.peak {
				name := strconv.Itoa(i)
				stats := &ProxyStatistics{Name: name}
				switch {
				case i >= 512:
					stats.LastCloseTime = clk.Now().Add(-time.Hour)
				case i >= tt.remaining:
					stats.LastCloseTime = clk.Now().Add(-time.Minute)
				}
				original[name] = stats
			}

			// The second pass must use the original peak, even after a partial cleanup.
			count, total := m.clearUselessInfo(30 * time.Minute)
			require.Equal(t, tt.peak, total)
			require.Equal(t, tt.peak-512, count)
			require.Equal(t, tt.peak, m.peakProxyStatsLen)

			count, total = m.ClearOfflineProxies()
			require.Equal(t, 512, total)
			require.Equal(t, 512-tt.remaining, count)
			require.Len(t, m.info.ProxyStatistics, tt.remaining)
			require.Same(t, original["0"], m.info.ProxyStatistics["0"])
			if tt.shrink {
				require.Equal(t, tt.remaining, m.peakProxyStatsLen)
			} else {
				require.Equal(t, tt.peak, m.peakProxyStatsLen)
			}
			// Only a rebuilt map is independent of the original.
			delete(original, "0")
			require.Equal(t, tt.shrink, m.hasProxyStatistics("0"))
		})
	}
}

func BenchmarkMemAddTrafficParallel(b *testing.B) {
	m := newServerMetrics()
	m.NewProxy("proxy", "tcp", "user", "client")
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.AddTrafficIn("proxy", "tcp", 1024)
			m.AddTrafficOut("proxy", "tcp", 1024)
		}
	})
}

var benchmarkProxyTypes = []string{"tcp", "udp", "http", "https", "tcpmux", "stcp", "xtcp", "sudp"}

func newBenchmarkServerMetrics() *serverMetrics {
	m := newServerMetrics()
	for i := range 1000 {
		m.NewProxy(strconv.Itoa(i), benchmarkProxyTypes[i%len(benchmarkProxyTypes)], "user", "client")
	}
	return m
}

func BenchmarkMemGetAllProxies(b *testing.B) {
	m := newBenchmarkServerMetrics()
	b.ReportAllocs()
	for b.Loop() {
		m.GetAllProxies()
	}
}

func BenchmarkMemGetProxiesByType8Calls(b *testing.B) {
	m := newBenchmarkServerMetrics()
	b.ReportAllocs()
	for b.Loop() {
		for _, typ := range benchmarkProxyTypes {
			m.GetProxiesByType(typ)
		}
	}
}

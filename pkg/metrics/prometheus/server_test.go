package prometheus

import (
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"
)

func newTestServerMetrics() (*serverMetrics, *clocktesting.FakeClock, *prometheus.Registry) {
	clk := clocktesting.NewFakeClock(time.Now())
	reg := prometheus.NewRegistry()
	return newServerMetricsWithClockAndRegistry(clk, reg), clk, reg
}

type sample struct {
	name   string
	labels prometheus.Labels
	value  float64
}

func gather(t *testing.T, reg *prometheus.Registry) []sample {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var samples []sample
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := prometheus.Labels{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			var value float64
			switch family.GetName() {
			case "frp_server_traffic_in", "frp_server_traffic_out":
				require.Equal(t, dto.MetricType_COUNTER, family.GetType())
				value = metric.GetCounter().GetValue()
			default:
				require.Equal(t, dto.MetricType_GAUGE, family.GetType())
				value = metric.GetGauge().GetValue()
			}
			samples = append(samples, sample{family.GetName(), labels, value})
		}
	}
	return samples
}

func TestServerMetricsExport(t *testing.T) {
	m, _, reg := newTestServerMetrics()
	m.NewClient()
	m.NewProxy("proxy", "tcp", "user", "client")
	m.OpenConnection("proxy", "tcp")
	m.AddTrafficIn("proxy", "tcp", 10)
	m.AddTrafficOut("proxy", "tcp", 20)

	// Gathering sorts labels, so also check the positional vector lookups.
	entry := m.proxies[proxyKey{"proxy", "tcp"}]
	require.Same(t, entry.proxyCountDetailed, m.proxyCountDetailed.WithLabelValues("tcp", "proxy"))
	require.Same(t, entry.connectionCount, m.connectionCount.WithLabelValues("proxy", "tcp"))
	require.Same(t, entry.trafficIn, m.trafficIn.WithLabelValues("proxy", "tcp"))
	require.Same(t, entry.trafficOut, m.trafficOut.WithLabelValues("proxy", "tcp"))

	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	require.ElementsMatch(t, []sample{
		{"frp_server_client_counts", prometheus.Labels{}, 1},
		{"frp_server_proxy_counts", prometheus.Labels{"type": "tcp"}, 1},
		{"frp_server_proxy_counts_detailed", labels, 1},
		{"frp_server_connection_counts", labels, 1},
		{"frp_server_traffic_in", labels, 10},
		{"frp_server_traffic_out", labels, 20},
	}, gather(t, reg))
}

func TestServerMetricsReconnectWithinGracePeriod(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	key := proxyKey{"proxy", "tcp"}
	m.NewProxy("proxy", "tcp", "", "")
	entry := m.proxies[key]
	m.AddTrafficIn("proxy", "tcp", 10)
	m.AddTrafficOut("proxy", "tcp", 20)
	m.CloseProxy("proxy", "tcp")
	require.Equal(t, clk.Now().UnixNano(), entry.closedAt)

	clk.Step(30*time.Minute - time.Nanosecond)
	m.cleanupExpired()
	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	offline := gather(t, reg)
	require.Len(t, offline, 6)
	require.Contains(t, offline, sample{"frp_server_proxy_counts_detailed", labels, 0})

	m.NewProxy("proxy", "tcp", "", "")
	require.Same(t, entry, m.proxies[key])
	require.Zero(t, entry.closedAt)
	clk.Step(time.Minute)
	m.cleanupExpired()
	m.AddTrafficIn("proxy", "tcp", 1)
	m.AddTrafficOut("proxy", "tcp", 2)
	online := gather(t, reg)
	require.Contains(t, online, sample{"frp_server_proxy_counts_detailed", labels, 1})
	require.Contains(t, online, sample{"frp_server_traffic_in", labels, 11})
	require.Contains(t, online, sample{"frp_server_traffic_out", labels, 22})
}

func TestServerMetricsReplacementBeforeClose(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	key := proxyKey{"proxy", "tcp"}
	m.NewProxy("proxy", "tcp", "", "old")
	m.NewProxy("proxy", "tcp", "", "new")
	m.CloseProxy("proxy", "tcp")
	entry := m.proxies[key]
	require.EqualValues(t, 1, entry.activeProxies)
	require.Zero(t, entry.closedAt)

	clk.Step(offlineProxyGracePeriod)
	m.cleanupExpired()
	require.Same(t, entry, m.proxies[key])
	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	require.Contains(t, gather(t, reg), sample{"frp_server_proxy_counts_detailed", labels, 1})

	m.CloseProxy("proxy", "tcp")
	require.Zero(t, entry.activeProxies)
	require.Equal(t, clk.Now().UnixNano(), entry.closedAt)
	clk.Step(offlineProxyGracePeriod - time.Nanosecond)
	m.cleanupExpired()
	require.Same(t, entry, m.proxies[key])
	clk.Step(time.Nanosecond)
	m.cleanupExpired()
	require.Empty(t, m.proxies)
}

func TestServerMetricsOpenBeforeNewProxy(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	key := proxyKey{"proxy", "tcp"}
	m.OpenConnection("proxy", "tcp")
	entry := m.proxies[key]
	require.NotNil(t, entry)
	require.Equal(t, 1, m.peakProxiesLen)
	require.Zero(t, entry.activeProxies)
	require.Equal(t, clk.Now().UnixNano(), entry.closedAt)
	require.EqualValues(t, 1, entry.activeConns.Load())
	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	require.Contains(t, gather(t, reg), sample{"frp_server_connection_counts", labels, 1})

	m.NewProxy("proxy", "tcp", "", "")
	require.Same(t, entry, m.proxies[key])
	require.EqualValues(t, 1, entry.activeProxies)
	require.Zero(t, entry.closedAt)
	m.CloseConnection("proxy", "tcp")
	require.Zero(t, entry.activeConns.Load())
	require.Zero(t, entry.closedAt)
	require.Contains(t, gather(t, reg), sample{"frp_server_connection_counts", labels, 0})
}

func TestServerMetricsEarlyConnectionsWithoutNewProxy(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	m.OpenConnection("proxy", "tcp")
	m.OpenConnection("proxy", "tcp")
	m.CloseConnection("proxy", "tcp")
	clk.Step(offlineProxyGracePeriod)
	m.cleanupExpired()
	require.Len(t, m.proxies, 1)

	clk.Step(time.Minute)
	m.CloseConnection("proxy", "tcp")
	clk.Step(offlineProxyGracePeriod - time.Nanosecond)
	m.cleanupExpired()
	require.Len(t, m.proxies, 1)
	clk.Step(time.Nanosecond)
	m.cleanupExpired()
	require.Empty(t, m.proxies)
	require.Equal(t, []sample{{"frp_server_client_counts", prometheus.Labels{}, 0}}, gather(t, reg))
}

func TestServerMetricsEvictionWithoutScrape(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	m.NewClient()
	m.NewProxy("proxy", "tcp", "", "")
	key := proxyKey{"proxy", "tcp"}
	old := m.proxies[key]
	m.AddTrafficIn("proxy", "tcp", 10)
	m.AddTrafficOut("proxy", "tcp", 20)
	m.CloseProxy("proxy", "tcp")
	clk.Step(30 * time.Minute)
	m.cleanupExpired()

	require.Empty(t, m.proxies)
	remaining := []sample{
		{"frp_server_client_counts", prometheus.Labels{}, 1},
		{"frp_server_proxy_counts", prometheus.Labels{"type": "tcp"}, 0},
	}
	require.ElementsMatch(t, remaining, gather(t, reg))
	m.CloseConnection("proxy", "tcp")
	m.AddTrafficIn("proxy", "tcp", 1)
	m.AddTrafficOut("proxy", "tcp", 2)
	require.Empty(t, m.proxies)
	require.ElementsMatch(t, remaining, gather(t, reg))

	m.OpenConnection("proxy", "tcp")
	fresh := m.proxies[key]
	require.NotNil(t, fresh)
	require.EqualValues(t, 1, fresh.activeConns.Load())
	require.NotSame(t, old.proxyCountDetailed, fresh.proxyCountDetailed)
	require.NotSame(t, old.connectionCount, fresh.connectionCount)
	require.NotSame(t, old.trafficIn, fresh.trafficIn)
	require.NotSame(t, old.trafficOut, fresh.trafficOut)
	m.NewProxy("proxy", "tcp", "", "")
	require.Same(t, fresh, m.proxies[key])
	m.CloseConnection("proxy", "tcp")
	require.Zero(t, fresh.activeConns.Load())
	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	require.ElementsMatch(t, []sample{
		{"frp_server_client_counts", prometheus.Labels{}, 1},
		{"frp_server_proxy_counts", prometheus.Labels{"type": "tcp"}, 1},
		{"frp_server_proxy_counts_detailed", labels, 1},
		{"frp_server_connection_counts", labels, 0},
		{"frp_server_traffic_in", labels, 0},
		{"frp_server_traffic_out", labels, 0},
	}, gather(t, reg))
}

func TestServerMetricsEvictionWaitsForConnections(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	m.NewProxy("proxy", "tcp", "", "")
	m.OpenConnection("proxy", "tcp")
	m.CloseProxy("proxy", "tcp")
	clk.Step(offlineProxyGracePeriod)
	m.cleanupExpired()

	require.Len(t, m.proxies, 1)
	m.AddTrafficOut("proxy", "tcp", 20)
	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	active := gather(t, reg)
	require.Len(t, active, 6)
	require.Contains(t, active, sample{"frp_server_connection_counts", labels, 1})
	require.Contains(t, active, sample{"frp_server_traffic_out", labels, 20})

	m.CloseConnection("proxy", "tcp")
	m.cleanupExpired()
	require.Len(t, m.proxies, 1)
	require.Contains(t, gather(t, reg), sample{"frp_server_connection_counts", labels, 0})
	clk.Step(cleanupInterval)
	m.cleanupExpired()
	require.Len(t, m.proxies, 1)

	// TCP and HTTP report final traffic after CloseConnection.
	m.AddTrafficIn("proxy", "tcp", 10)
	m.AddTrafficOut("proxy", "tcp", 2)
	final := gather(t, reg)
	require.Contains(t, final, sample{"frp_server_traffic_in", labels, 10})
	require.Contains(t, final, sample{"frp_server_traffic_out", labels, 22})

	clk.Step(offlineProxyGracePeriod - cleanupInterval - time.Nanosecond)
	m.cleanupExpired()
	require.Len(t, m.proxies, 1)
	clk.Step(time.Nanosecond)
	m.cleanupExpired()
	require.Empty(t, m.proxies)
	require.Len(t, gather(t, reg), 2)
}

func TestServerMetricsProxyTypeChange(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
	m.NewProxy("proxy", "tcp", "", "")
	m.CloseProxy("proxy", "tcp")
	m.NewProxy("proxy", "udp", "", "")
	m.AddTrafficIn("proxy", "udp", 10)
	require.Len(t, m.proxies, 2)
	clk.Step(offlineProxyGracePeriod)
	m.cleanupExpired()

	require.Len(t, m.proxies, 1)
	require.Contains(t, m.proxies, proxyKey{"proxy", "udp"})
	labels := prometheus.Labels{"name": "proxy", "type": "udp"}
	require.ElementsMatch(t, []sample{
		{"frp_server_client_counts", prometheus.Labels{}, 0},
		{"frp_server_proxy_counts", prometheus.Labels{"type": "tcp"}, 0},
		{"frp_server_proxy_counts", prometheus.Labels{"type": "udp"}, 1},
		{"frp_server_proxy_counts_detailed", labels, 1},
		{"frp_server_connection_counts", labels, 0},
		{"frp_server_traffic_in", labels, 10},
		{"frp_server_traffic_out", labels, 0},
	}, gather(t, reg))
}

func TestServerMetricsShrinkProxies(t *testing.T) {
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
			m, clk, _ := newTestServerMetrics()
			for i := range tt.peak {
				name := strconv.Itoa(i)
				m.NewProxy(name, "tcp", "", "")
				if i >= 512 {
					m.CloseProxy(name, "tcp")
				}
			}
			original := m.proxies
			require.Equal(t, tt.peak, m.peakProxiesLen)
			clk.Step(offlineProxyGracePeriod)
			m.cleanupExpired()
			require.Len(t, m.proxies, 512)
			require.Equal(t, tt.peak, m.peakProxiesLen)

			// The second pass must still use the original peak.
			for i := tt.remaining; i < 512; i++ {
				m.CloseProxy(strconv.Itoa(i), "tcp")
			}
			clk.Step(offlineProxyGracePeriod)
			m.cleanupExpired()
			require.Len(t, m.proxies, tt.remaining)
			if tt.shrink {
				require.Equal(t, tt.remaining, m.peakProxiesLen)
			} else {
				require.Equal(t, tt.peak, m.peakProxiesLen)
			}
			key := proxyKey{"0", "tcp"}
			require.Same(t, original[key], m.proxies[key])
			delete(original, key)
			_, ok := m.proxies[key]
			require.Equal(t, tt.shrink, ok)
		})
	}
}

func TestServerMetricsStartOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, clk, _ := newTestServerMetrics()
		stop := make(chan struct{})
		defer close(stop)
		m.stopCh = stop
		original := sm
		sm = m
		defer func() { sm = original }()

		m.NewProxy("proxy", "tcp", "", "")
		m.CloseProxy("proxy", "tcp")
		clk.Step(offlineProxyGracePeriod)
		synctest.Wait()
		require.Zero(t, clk.Waiters())
		for range 8 {
			go Start()
		}
		synctest.Wait()
		require.Equal(t, 1, clk.Waiters())

		clk.Step(time.Minute - time.Nanosecond)
		synctest.Wait()
		require.NotNil(t, m.lookupProxy("proxy", "tcp"))
		clk.Step(time.Nanosecond)
		synctest.Wait()
		require.Nil(t, m.lookupProxy("proxy", "tcp"))
	})
}

func TestServerMetricsConcurrentAccess(t *testing.T) {
	m, clk, reg := newTestServerMetrics()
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
		// Let the first registration race with the first connections.
		m.NewProxy("proxy", "tcp", "", "")
		for range iterations {
			m.CloseProxy("proxy", "tcp")
			m.NewProxy("proxy", "tcp", "", "")
			m.NewProxy("other", "udp", "", "")
			m.CloseProxy("other", "udp")
			clk.Step(offlineProxyGracePeriod)
		}
	})
	wg.Go(func() {
		for range iterations {
			m.cleanupExpired()
		}
	})
	wg.Wait()
	m.cleanupExpired()

	require.Len(t, m.proxies, 1)
	require.Zero(t, m.proxies[proxyKey{"proxy", "tcp"}].activeConns.Load())
	labels := prometheus.Labels{"name": "proxy", "type": "tcp"}
	samples := gather(t, reg)
	require.Contains(t, samples, sample{"frp_server_connection_counts", labels, 0})
	require.Contains(t, samples, sample{"frp_server_traffic_in", labels, writers * iterations})
	require.Contains(t, samples, sample{"frp_server_traffic_out", labels, writers * iterations * 2})
}

func newBenchmarkServerMetrics() *serverMetrics {
	m := newServerMetricsWithClockAndRegistry(nil, prometheus.NewRegistry())
	m.NewProxy("proxy", "tcp", "user", "client")
	return m
}

func BenchmarkPrometheusAddTrafficParallel(b *testing.B) {
	m := newBenchmarkServerMetrics()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.AddTrafficIn("proxy", "tcp", 1024)
			m.AddTrafficOut("proxy", "tcp", 1024)
		}
	})
}

func BenchmarkPrometheusAddTraffic(b *testing.B) {
	m := newBenchmarkServerMetrics()
	b.ReportAllocs()
	for b.Loop() {
		m.AddTrafficIn("proxy", "tcp", 1024)
		m.AddTrafficOut("proxy", "tcp", 1024)
	}
}

func BenchmarkPrometheusOpenCloseConnection(b *testing.B) {
	m := newBenchmarkServerMetrics()
	b.ReportAllocs()
	for b.Loop() {
		m.OpenConnection("proxy", "tcp")
		m.CloseConnection("proxy", "tcp")
	}
}

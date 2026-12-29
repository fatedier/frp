package prometheus

import (
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/utils/clock"

	"github.com/fatedier/frp/server/metrics"
)

const (
	namespace       = "frp"
	serverSubsystem = "server"

	offlineProxyGracePeriod = 30 * time.Minute
	cleanupInterval         = 1 * time.Minute
)

var (
	sm = newServerMetricsWithClockAndRegistry(nil, nil)

	ServerMetrics metrics.ServerMetrics = sm
)

// Start enables periodic cleanup of offline proxy metrics.
func Start() {
	sm.start()
}

type proxyKey struct {
	name      string
	proxyType string
}

type proxyMetrics struct {
	proxyCountDetailed prometheus.Gauge
	connectionCount    prometheus.Gauge
	trafficIn          prometheus.Counter
	trafficOut         prometheus.Counter
	activeConns        atomic.Int64

	// Protected by serverMetrics.mu.
	activeProxies int64
	closedAt      int64 // Unix nanoseconds, or zero while online.
}

type serverMetrics struct {
	clientCount        prometheus.Gauge
	proxyCount         *prometheus.GaugeVec
	proxyCountDetailed *prometheus.GaugeVec
	connectionCount    *prometheus.GaugeVec
	trafficIn          *prometheus.CounterVec
	trafficOut         *prometheus.CounterVec

	mu             sync.RWMutex
	proxies        map[proxyKey]*proxyMetrics
	peakProxiesLen int
	clock          clock.WithTicker
	runOnce        sync.Once
	stopCh         <-chan struct{}
}

func (m *serverMetrics) start() {
	m.runOnce.Do(func() {
		go m.runUntil(m.stopCh)
	})
}

func (m *serverMetrics) runUntil(stopCh <-chan struct{}) {
	ticker := m.clock.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C():
			m.cleanupExpired()
		case <-stopCh:
			return
		}
	}
}

func (m *serverMetrics) cleanupExpired() {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now().UnixNano()
	total := len(m.proxies)
	m.peakProxiesLen = max(m.peakProxiesLen, total)
	for key, entry := range m.proxies {
		if entry.activeProxies > 0 || entry.closedAt <= 0 ||
			now-entry.closedAt < int64(offlineProxyGracePeriod) || entry.activeConns.Load() > 0 {
			continue
		}
		delete(m.proxies, key)
		m.proxyCountDetailed.DeleteLabelValues(key.proxyType, key.name)
		m.connectionCount.DeleteLabelValues(key.name, key.proxyType)
		m.trafficIn.DeleteLabelValues(key.name, key.proxyType)
		m.trafficOut.DeleteLabelValues(key.name, key.proxyType)
	}

	remaining := len(m.proxies)
	evicted := total - remaining
	if evicted > 0 && m.peakProxiesLen >= 1024 && remaining <= m.peakProxiesLen/4 {
		// maps.Clone preserves the old table capacity even after large deletions.
		proxies := make(map[proxyKey]*proxyMetrics, remaining)
		maps.Copy(proxies, m.proxies)
		m.proxies = proxies
		m.peakProxiesLen = remaining
	}
}

func (m *serverMetrics) NewClient() {
	m.clientCount.Inc()
}

func (m *serverMetrics) CloseClient() {
	m.clientCount.Dec()
}

func (m *serverMetrics) newProxyMetricsLocked(key proxyKey) *proxyMetrics {
	entry := &proxyMetrics{
		proxyCountDetailed: m.proxyCountDetailed.WithLabelValues(key.proxyType, key.name),
		connectionCount:    m.connectionCount.WithLabelValues(key.name, key.proxyType),
		trafficIn:          m.trafficIn.WithLabelValues(key.name, key.proxyType),
		trafficOut:         m.trafficOut.WithLabelValues(key.name, key.proxyType),
	}
	m.proxies[key] = entry
	m.peakProxiesLen = max(m.peakProxiesLen, len(m.proxies))
	return entry
}

func (m *serverMetrics) NewProxy(name string, proxyType string, _ string, _ string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	key := proxyKey{name, proxyType}
	entry := m.proxies[key]
	if entry == nil {
		entry = m.newProxyMetricsLocked(key)
	}
	// A replacement can register before the old control reports CloseProxy.
	entry.activeProxies++
	entry.closedAt = 0
	m.proxyCount.WithLabelValues(proxyType).Inc()
	entry.proxyCountDetailed.Inc()
}

func (m *serverMetrics) CloseProxy(name string, proxyType string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.proxyCount.WithLabelValues(proxyType).Dec()
	if entry := m.proxies[proxyKey{name, proxyType}]; entry != nil {
		entry.proxyCountDetailed.Dec()
		if entry.activeProxies > 0 {
			entry.activeProxies--
		}
		if entry.activeProxies == 0 {
			entry.closedAt = m.clock.Now().UnixNano()
		}
	}
}

// Only the cached handles and activeConns are safe to use after unlocking.
func (m *serverMetrics) lookupProxy(name, proxyType string) *proxyMetrics {
	m.mu.RLock()
	entry := m.proxies[proxyKey{name, proxyType}]
	m.mu.RUnlock()
	return entry
}

func (m *serverMetrics) OpenConnection(name string, proxyType string) {
	key := proxyKey{name, proxyType}
	m.mu.RLock()
	entry := m.proxies[key]
	if entry != nil {
		// Prevent cleanup from evicting this entry before the gauge is updated.
		entry.activeConns.Add(1)
	}
	m.mu.RUnlock()
	if entry == nil {
		// The proxy can accept connections before its NewProxy callback.
		m.mu.Lock()
		entry = m.proxies[key]
		if entry == nil {
			entry = m.newProxyMetricsLocked(key)
			entry.closedAt = m.clock.Now().UnixNano()
		}
		entry.activeConns.Add(1)
		m.mu.Unlock()
	}
	entry.connectionCount.Inc()
}

func (m *serverMetrics) CloseConnection(name string, proxyType string) {
	m.mu.RLock()
	entry := m.proxies[proxyKey{name, proxyType}]
	online := entry != nil && entry.activeProxies > 0
	m.mu.RUnlock()
	if entry == nil {
		return
	}

	entry.connectionCount.Dec()
	if online {
		entry.activeConns.Add(-1)
		return
	}

	// Keep the entry for final traffic reported after CloseConnection.
	m.mu.Lock()
	if entry.activeConns.Add(-1) == 0 && entry.activeProxies == 0 {
		entry.closedAt = m.clock.Now().UnixNano()
	}
	m.mu.Unlock()
}

func (m *serverMetrics) AddTrafficIn(name string, proxyType string, trafficBytes int64) {
	if entry := m.lookupProxy(name, proxyType); entry != nil {
		entry.trafficIn.Add(float64(trafficBytes))
	}
}

func (m *serverMetrics) AddTrafficOut(name string, proxyType string, trafficBytes int64) {
	if entry := m.lookupProxy(name, proxyType); entry != nil {
		entry.trafficOut.Add(float64(trafficBytes))
	}
}

func newServerMetricsWithClockAndRegistry(clk clock.WithTicker, reg prometheus.Registerer) *serverMetrics {
	if clk == nil {
		clk = clock.RealClock{}
	}
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	m := &serverMetrics{
		clock:   clk,
		proxies: make(map[proxyKey]*proxyMetrics),
		clientCount: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: serverSubsystem,
			Name:      "client_counts",
			Help:      "The current client counts of frps",
		}),
		proxyCount: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: serverSubsystem,
			Name:      "proxy_counts",
			Help:      "The current proxy counts",
		}, []string{"type"}),
		proxyCountDetailed: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: serverSubsystem,
			Name:      "proxy_counts_detailed",
			Help:      "The current number of proxies grouped by type and name",
		}, []string{"type", "name"}),
		connectionCount: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: serverSubsystem,
			Name:      "connection_counts",
			Help:      "The current connection counts",
		}, []string{"name", "type"}),
		trafficIn: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: serverSubsystem,
			Name:      "traffic_in",
			Help:      "The total in traffic",
		}, []string{"name", "type"}),
		trafficOut: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: serverSubsystem,
			Name:      "traffic_out",
			Help:      "The total out traffic",
		}, []string{"name", "type"}),
	}
	reg.MustRegister(m.clientCount, m.proxyCount, m.proxyCountDetailed, m.connectionCount, m.trafficIn, m.trafficOut)
	return m
}

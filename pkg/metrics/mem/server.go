// Copyright 2019 fatedier, fatedier@gmail.com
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

package mem

import (
	"maps"
	"sync"
	"time"

	"k8s.io/utils/clock"

	"github.com/fatedier/frp/pkg/util/log"
	"github.com/fatedier/frp/pkg/util/metric"
	server "github.com/fatedier/frp/server/metrics"
)

var (
	sm = newServerMetrics()

	ServerMetrics  server.ServerMetrics = sm
	StatsCollector Collector            = sm
)

// Start enables periodic cleanup of offline proxy statistics.
func Start() {
	sm.start()
}

type serverMetrics struct {
	info              *ServerStatistics
	clock             clock.WithTicker
	mu                sync.RWMutex
	peakProxyStatsLen int
	runOnce           sync.Once
	stopCh            <-chan struct{}
}

func newServerMetrics() *serverMetrics {
	return newServerMetricsWithClock(clock.RealClock{})
}

func newServerMetricsWithClock(clk clock.WithTicker) *serverMetrics {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &serverMetrics{
		clock: clk,
		info: &ServerStatistics{
			TotalTrafficIn:  metric.NewDateCounter(ReserveDays),
			TotalTrafficOut: metric.NewDateCounter(ReserveDays),
			CurConns:        metric.NewCounter(),

			ClientCounts:    metric.NewCounter(),
			ProxyTypeCounts: make(map[string]metric.Counter),

			ProxyStatistics: make(map[string]*ProxyStatistics),
		},
	}
}

func (m *serverMetrics) start() {
	m.runOnce.Do(m.run)
}

func (m *serverMetrics) run() {
	go m.runUntil(m.stopCh)
}

func (m *serverMetrics) runUntil(stopCh <-chan struct{}) {
	ticker := m.clock.NewTicker(12 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C():
			start := m.clock.Now()
			count, total := m.clearUselessInfo(time.Duration(7*24) * time.Hour)
			log.Debugf("clear useless proxy statistics data count %d/%d, cost %v", count, total, m.clock.Since(start))
		case <-stopCh:
			return
		}
	}
}

func (m *serverMetrics) clearUselessInfo(continuousOfflineDuration time.Duration) (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	total := len(m.info.ProxyStatistics)
	m.peakProxyStatsLen = max(m.peakProxyStatsLen, total)
	for name, data := range m.info.ProxyStatistics {
		if m.shouldClearProxyStats(data, continuousOfflineDuration) {
			delete(m.info.ProxyStatistics, name)
			count++
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("clear proxy [%s]'s statistics data, lastCloseTime: [%s]", name, data.LastCloseTime.String())
			}
		}
	}
	remaining := len(m.info.ProxyStatistics)
	if count > 0 && m.peakProxyStatsLen >= 1024 && remaining <= m.peakProxyStatsLen/4 {
		// maps.Clone preserves the old table capacity even after large deletions.
		newMap := make(map[string]*ProxyStatistics, remaining)
		maps.Copy(newMap, m.info.ProxyStatistics)
		m.info.ProxyStatistics = newMap
		m.peakProxyStatsLen = remaining
	}
	return count, total
}

func (m *serverMetrics) shouldClearProxyStats(data *ProxyStatistics, continuousOfflineDuration time.Duration) bool {
	return !data.LastCloseTime.IsZero() &&
		data.LastStartTime.Before(data.LastCloseTime) &&
		m.clock.Since(data.LastCloseTime) > continuousOfflineDuration
}

func (m *serverMetrics) ClearOfflineProxies() (int, int) {
	return m.clearUselessInfo(0)
}

func (m *serverMetrics) PruneOfflineProxies() (int, int) {
	return m.clearUselessInfo(0)
}

func (m *serverMetrics) NewClient() {
	m.info.ClientCounts.Inc(1)
}

func (m *serverMetrics) CloseClient() {
	m.info.ClientCounts.Dec(1)
}

func (m *serverMetrics) NewProxy(name string, proxyType string, user string, clientID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	counter, ok := m.info.ProxyTypeCounts[proxyType]
	if !ok {
		counter = metric.NewCounter()
	}
	counter.Inc(1)
	m.info.ProxyTypeCounts[proxyType] = counter

	proxyStats, ok := m.info.ProxyStatistics[name]
	if !ok || proxyStats.ProxyType != proxyType {
		proxyStats = &ProxyStatistics{
			Name:       name,
			ProxyType:  proxyType,
			CurConns:   metric.NewCounter(),
			TrafficIn:  metric.NewDateCounter(ReserveDays),
			TrafficOut: metric.NewDateCounter(ReserveDays),
		}
		m.info.ProxyStatistics[name] = proxyStats
	}
	m.peakProxyStatsLen = max(m.peakProxyStatsLen, len(m.info.ProxyStatistics))
	proxyStats.User = user
	proxyStats.ClientID = clientID
	proxyStats.LastStartTime = m.clock.Now()
}

func (m *serverMetrics) CloseProxy(name string, proxyType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if counter, ok := m.info.ProxyTypeCounts[proxyType]; ok {
		counter.Dec(1)
	}
	if proxyStats, ok := m.info.ProxyStatistics[name]; ok && proxyStats.ProxyType == proxyType {
		proxyStats.LastCloseTime = m.clock.Now()
	}
}

// Only the counter references are safe to use after releasing the lock.
func (m *serverMetrics) proxyCounters(name, proxyType string) *ProxyStatistics {
	m.mu.RLock()
	proxyStats := m.info.ProxyStatistics[name]
	m.mu.RUnlock()
	if proxyStats == nil || proxyStats.ProxyType != proxyType {
		return nil
	}
	return proxyStats
}

func (m *serverMetrics) OpenConnection(name string, proxyType string) {
	m.info.CurConns.Inc(1)
	if proxyStats := m.proxyCounters(name, proxyType); proxyStats != nil {
		proxyStats.CurConns.Inc(1)
	}
}

func (m *serverMetrics) CloseConnection(name string, proxyType string) {
	m.info.CurConns.Dec(1)
	if proxyStats := m.proxyCounters(name, proxyType); proxyStats != nil {
		proxyStats.CurConns.Dec(1)
	}
}

func (m *serverMetrics) AddTrafficIn(name string, proxyType string, trafficBytes int64) {
	m.info.TotalTrafficIn.Inc(trafficBytes)
	if proxyStats := m.proxyCounters(name, proxyType); proxyStats != nil {
		proxyStats.TrafficIn.Inc(trafficBytes)
	}
}

func (m *serverMetrics) AddTrafficOut(name string, proxyType string, trafficBytes int64) {
	m.info.TotalTrafficOut.Inc(trafficBytes)
	if proxyStats := m.proxyCounters(name, proxyType); proxyStats != nil {
		proxyStats.TrafficOut.Inc(trafficBytes)
	}
}

// Get stats data api.

func (m *serverMetrics) GetServer() *ServerStats {
	s := &ServerStats{
		TotalTrafficIn:  m.info.TotalTrafficIn.TodayCount(),
		TotalTrafficOut: m.info.TotalTrafficOut.TodayCount(),
		CurConns:        int64(m.info.CurConns.Count()),
		ClientCounts:    int64(m.info.ClientCounts.Count()),
	}
	m.mu.RLock()
	s.ProxyTypeCounts = make(map[string]int64, len(m.info.ProxyTypeCounts))
	for k, v := range m.info.ProxyTypeCounts {
		s.ProxyTypeCounts[k] = int64(v.Count())
	}
	m.mu.RUnlock()
	return s
}

func toProxyStats(proxyStats *ProxyStatistics) *ProxyStats {
	ps := &ProxyStats{
		Name:            proxyStats.Name,
		Type:            proxyStats.ProxyType,
		User:            proxyStats.User,
		ClientID:        proxyStats.ClientID,
		TodayTrafficIn:  proxyStats.TrafficIn.TodayCount(),
		TodayTrafficOut: proxyStats.TrafficOut.TodayCount(),
		CurConns:        int64(proxyStats.CurConns.Count()),
	}
	if !proxyStats.LastStartTime.IsZero() {
		ps.LastStartTime = proxyStats.LastStartTime.Format("01-02 15:04:05")
		ps.LastStartAt = proxyStats.LastStartTime.Unix()
	}
	if !proxyStats.LastCloseTime.IsZero() {
		ps.LastCloseTime = proxyStats.LastCloseTime.Format("01-02 15:04:05")
		ps.LastCloseAt = proxyStats.LastCloseTime.Unix()
	}
	return ps
}

func (m *serverMetrics) GetAllProxies() []*ProxyStats {
	return m.getProxies(nil)
}

func (m *serverMetrics) GetProxiesByType(proxyType string) []*ProxyStats {
	return m.getProxies(&proxyType)
}

func (m *serverMetrics) getProxies(proxyType *string) []*ProxyStats {
	m.mu.RLock()
	size := len(m.info.ProxyStatistics)
	if proxyType != nil {
		size /= max(1, len(m.info.ProxyTypeCounts))
	}
	snapshots := make([]ProxyStatistics, 0, size)
	for _, proxyStats := range m.info.ProxyStatistics {
		if proxyType != nil && proxyStats.ProxyType != *proxyType {
			continue
		}
		snapshots = append(snapshots, *proxyStats)
	}
	m.mu.RUnlock()

	res := make([]*ProxyStats, len(snapshots))
	for i := range snapshots {
		res[i] = toProxyStats(&snapshots[i])
	}
	return res
}

func (m *serverMetrics) proxySnapshot(name string) (ProxyStatistics, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if stats := m.info.ProxyStatistics[name]; stats != nil {
		return *stats, true
	}
	return ProxyStatistics{}, false
}

func (m *serverMetrics) GetProxiesByTypeAndName(proxyType string, proxyName string) *ProxyStats {
	stats, ok := m.proxySnapshot(proxyName)
	if !ok || stats.ProxyType != proxyType {
		return nil
	}
	return toProxyStats(&stats)
}

func (m *serverMetrics) GetProxyByName(proxyName string) *ProxyStats {
	stats, ok := m.proxySnapshot(proxyName)
	if !ok {
		return nil
	}
	return toProxyStats(&stats)
}

func (m *serverMetrics) GetProxyTraffic(name string) *ProxyTrafficInfo {
	stats, ok := m.proxySnapshot(name)
	if !ok {
		return nil
	}
	return &ProxyTrafficInfo{
		Name:       name,
		TrafficIn:  stats.TrafficIn.GetLastDaysCount(ReserveDays),
		TrafficOut: stats.TrafficOut.GetLastDaysCount(ReserveDays),
	}
}

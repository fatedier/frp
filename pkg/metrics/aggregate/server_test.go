package aggregate

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/metrics/mem"
	"github.com/fatedier/frp/pkg/metrics/prometheus"
	"github.com/fatedier/frp/server/metrics"
)

type countingCollector struct {
	calls atomic.Int64
}

func (c *countingCollector) NewClient()                              { c.calls.Add(1) }
func (c *countingCollector) CloseClient()                            { c.calls.Add(1) }
func (c *countingCollector) NewProxy(string, string, string, string) { c.calls.Add(1) }
func (c *countingCollector) CloseProxy(string, string)               { c.calls.Add(1) }
func (c *countingCollector) OpenConnection(string, string)           { c.calls.Add(1) }
func (c *countingCollector) CloseConnection(string, string)          { c.calls.Add(1) }
func (c *countingCollector) AddTrafficIn(string, string, int64)      { c.calls.Add(1) }
func (c *countingCollector) AddTrafficOut(string, string, int64)     { c.calls.Add(1) }

func TestServerMetricsAdd(t *testing.T) {
	m := &serverMetrics{}
	m.NewClient()
	m.Add(nil)
	require.Empty(t, m.collectors())

	first := &countingCollector{}
	m.Add(first)
	before := m.collectors()
	second := &countingCollector{}
	m.Add(second)

	require.Len(t, before, 1)
	require.Len(t, m.collectors(), 2)
	m.NewClient()
	require.EqualValues(t, 1, first.calls.Load())
	require.EqualValues(t, 1, second.calls.Load())
}

func TestServerMetricsConcurrentAddAndForward(t *testing.T) {
	m := &serverMetrics{}
	first := &countingCollector{}
	m.Add(first)

	const workers, iterations = 8, 100
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			m.Add(&countingCollector{})
		})
		wg.Go(func() {
			for range iterations {
				m.NewClient()
				m.NewProxy("proxy", "tcp", "user", "client")
				m.OpenConnection("proxy", "tcp")
				m.AddTrafficIn("proxy", "tcp", 1)
				m.AddTrafficOut("proxy", "tcp", 2)
				m.CloseConnection("proxy", "tcp")
				m.CloseProxy("proxy", "tcp")
				m.CloseClient()
			}
		})
	}
	wg.Wait()
	require.Len(t, m.collectors(), workers+1)
	require.EqualValues(t, workers*iterations*8, first.calls.Load())
}

func TestEnableCollectorsOnce(t *testing.T) {
	original := sm
	sm = &serverMetrics{}
	t.Cleanup(func() { sm = original })

	for range 3 {
		EnableMem()
		EnablePrometheus()
	}
	require.Equal(t, []metrics.ServerMetrics{mem.ServerMetrics, prometheus.ServerMetrics}, sm.collectors())
	before := mem.StatsCollector.GetServer().ClientCounts
	sm.NewClient()
	defer sm.CloseClient()
	require.Equal(t, before+1, mem.StatsCollector.GetServer().ClientCounts)
}

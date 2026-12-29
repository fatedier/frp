// Copyright 2020 fatedier, fatedier@gmail.com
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

package aggregate

import (
	"sync"
	"sync/atomic"

	"github.com/fatedier/frp/pkg/metrics/mem"
	"github.com/fatedier/frp/pkg/metrics/prometheus"
	"github.com/fatedier/frp/server/metrics"
)

// EnableMem starts collecting in-memory server metrics.
func EnableMem() {
	sm.memOnce.Do(func() {
		mem.Start()
		sm.Add(mem.ServerMetrics)
	})
}

// EnablePrometheus starts collecting Prometheus server metrics.
func EnablePrometheus() {
	sm.promOnce.Do(func() {
		prometheus.Start()
		sm.Add(prometheus.ServerMetrics)
	})
}

var sm = &serverMetrics{}

func init() {
	metrics.Register(sm)
}

type serverMetrics struct {
	memOnce  sync.Once
	promOnce sync.Once
	mu       sync.Mutex
	ms       atomic.Pointer[[]metrics.ServerMetrics]
}

func (m *serverMetrics) Add(collector metrics.ServerMetrics) {
	if collector == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.collectors()
	// Published slices are immutable so forwarding never takes the writer lock.
	next := make([]metrics.ServerMetrics, len(current)+1)
	copy(next, current)
	next[len(current)] = collector
	m.ms.Store(&next)
}

func (m *serverMetrics) collectors() []metrics.ServerMetrics {
	if p := m.ms.Load(); p != nil {
		return *p
	}
	return nil
}

func (m *serverMetrics) NewClient() {
	for _, v := range m.collectors() {
		v.NewClient()
	}
}

func (m *serverMetrics) CloseClient() {
	for _, v := range m.collectors() {
		v.CloseClient()
	}
}

func (m *serverMetrics) NewProxy(name string, proxyType string, user string, clientID string) {
	for _, v := range m.collectors() {
		v.NewProxy(name, proxyType, user, clientID)
	}
}

func (m *serverMetrics) CloseProxy(name string, proxyType string) {
	for _, v := range m.collectors() {
		v.CloseProxy(name, proxyType)
	}
}

func (m *serverMetrics) OpenConnection(name string, proxyType string) {
	for _, v := range m.collectors() {
		v.OpenConnection(name, proxyType)
	}
}

func (m *serverMetrics) CloseConnection(name string, proxyType string) {
	for _, v := range m.collectors() {
		v.CloseConnection(name, proxyType)
	}
}

func (m *serverMetrics) AddTrafficIn(name string, proxyType string, trafficBytes int64) {
	for _, v := range m.collectors() {
		v.AddTrafficIn(name, proxyType, trafficBytes)
	}
}

func (m *serverMetrics) AddTrafficOut(name string, proxyType string, trafficBytes int64) {
	for _, v := range m.collectors() {
		v.AddTrafficOut(name, proxyType, trafficBytes)
	}
}

// Copyright 2017 fatedier, fatedier@gmail.com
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

package metric

import (
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/utils/clock"
)

type DateCounter interface {
	TodayCount() int64
	GetLastDaysCount(lastdays int64) []int64
	Inc(int64)
	Dec(int64)
	Snapshot() DateCounter
	Clear()
}

func NewDateCounter(reserveDays int64) DateCounter {
	return newStandardDateCounter(reserveDays)
}

// Only count changes after the bucket is published.
type dayBucket struct {
	year  int
	month time.Month
	day   int
	count atomic.Int64
}

type StandardDateCounter struct {
	reserveDays int64
	buckets     []*dayBucket
	today       atomic.Pointer[dayBucket]
	clock       clock.PassiveClock

	lastUpdateDate time.Time
	mu             sync.Mutex
}

func newStandardDateCounter(reserveDays int64) *StandardDateCounter {
	return newStandardDateCounterWithClock(reserveDays, clock.RealClock{})
}

func newStandardDateCounterWithClock(reserveDays int64, clk clock.PassiveClock) *StandardDateCounter {
	if clk == nil {
		clk = clock.RealClock{}
	}
	c := &StandardDateCounter{reserveDays: max(reserveDays, 1), clock: clk}
	c.rotate(clk.Now().Date())
	return c
}

func (c *StandardDateCounter) TodayCount() int64 {
	now := c.clock.Now()
	y, m, d := now.Date()
	if b := c.today.Load(); b != nil && b.year == y && b.month == m && b.day == d {
		return b.count.Load()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rotate(y, m, d)
	return c.buckets[0].count.Load()
}

func (c *StandardDateCounter) GetLastDaysCount(lastdays int64) []int64 {
	if lastdays > c.reserveDays {
		lastdays = c.reserveDays
	}
	counts := make([]int64, lastdays)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.rotate(c.clock.Now().Date())
	for i := range counts {
		counts[i] = c.buckets[i].count.Load()
	}
	return counts
}

func (c *StandardDateCounter) Inc(count int64) {
	now := c.clock.Now()
	y, m, d := now.Date()
	if b := c.today.Load(); b != nil && b.year == y && b.month == m && b.day == d {
		b.count.Add(count)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rotate(y, m, d)
	c.buckets[0].count.Add(count)
}

func (c *StandardDateCounter) Dec(count int64) {
	c.Inc(-count)
}

func (c *StandardDateCounter) Snapshot() DateCounter {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rotate(c.clock.Now().Date())
	tmp := &StandardDateCounter{
		reserveDays:    c.reserveDays,
		buckets:        make([]*dayBucket, c.reserveDays),
		clock:          c.clock,
		lastUpdateDate: c.lastUpdateDate,
	}
	for i, b := range c.buckets {
		tmp.buckets[i] = &dayBucket{year: b.year, month: b.month, day: b.day}
		tmp.buckets[i].count.Store(b.count.Load())
	}
	tmp.today.Store(tmp.buckets[0])
	return tmp
}

func (c *StandardDateCounter) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.buckets {
		b.count.Store(0)
	}
}

// rotate requires c.mu after construction.
func (c *StandardDateCounter) rotate(y int, m time.Month, d int) {
	// Use midnight UTC for calendar arithmetic regardless of local day length.
	date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	days := int(c.reserveDays)
	if c.buckets != nil {
		days = min(days, int(date.Sub(c.lastUpdateDate)/(24*time.Hour)))
		if days <= 0 {
			return
		}
	}

	// Move pointers so an in-flight Add to yesterday still reaches its bucket.
	newBuckets := make([]*dayBucket, c.reserveDays)
	copy(newBuckets[days:], c.buckets)
	newBuckets[0] = &dayBucket{year: y, month: m, day: d}
	for i := 1; i < days; i++ {
		newBuckets[i] = &dayBucket{}
	}
	c.buckets = newBuckets
	c.lastUpdateDate = date
	c.today.Store(newBuckets[0])
}

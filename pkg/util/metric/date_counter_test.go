package metric

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"
)

func setBucketCounts(dc *StandardDateCounter, counts ...int64) {
	for i, count := range counts {
		dc.buckets[i].count.Store(count)
	}
}

func TestDateCounter(t *testing.T) {
	require := require.New(t)

	dc := NewDateCounter(3)
	dc.Inc(10)
	require.EqualValues(10, dc.TodayCount())

	dc.Dec(5)
	require.EqualValues(5, dc.TodayCount())

	counts := dc.GetLastDaysCount(3)
	require.EqualValues(3, len(counts))
	require.EqualValues(5, counts[0])
	require.EqualValues(0, counts[1])
	require.EqualValues(0, counts[2])

	dcTmp := dc.Snapshot()
	require.EqualValues(5, dcTmp.TodayCount())
}

func TestDateCounterRotate(t *testing.T) {
	loc := time.FixedZone("test", 8*60*60)
	lastUpdateDate := time.Date(2026, time.May, 8, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name               string
		now                time.Time
		want               []int64
		wantLastUpdateDate time.Time
	}{
		{
			name:               "same day",
			now:                time.Date(2026, time.May, 8, 12, 30, 0, 0, loc),
			want:               []int64{10, 7, 3},
			wantLastUpdateDate: lastUpdateDate,
		},
		{
			name:               "clock skew",
			now:                time.Date(2026, time.May, 7, 12, 30, 0, 0, loc),
			want:               []int64{10, 7, 3},
			wantLastUpdateDate: lastUpdateDate,
		},
		{
			name:               "one day",
			now:                time.Date(2026, time.May, 9, 12, 30, 0, 0, loc),
			want:               []int64{0, 10, 7},
			wantLastUpdateDate: time.Date(2026, time.May, 9, 0, 0, 0, 0, time.UTC),
		},
		{
			name:               "two days",
			now:                time.Date(2026, time.May, 10, 12, 30, 0, 0, loc),
			want:               []int64{0, 0, 10},
			wantLastUpdateDate: time.Date(2026, time.May, 10, 0, 0, 0, 0, time.UTC),
		},
		{
			name:               "all reserved days elapsed",
			now:                time.Date(2026, time.May, 11, 12, 30, 0, 0, loc),
			want:               []int64{0, 0, 0},
			wantLastUpdateDate: time.Date(2026, time.May, 11, 0, 0, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			clk := clocktesting.NewFakeClock(lastUpdateDate)
			dc := newStandardDateCounterWithClock(3, clk)
			setBucketCounts(dc, 10, 7, 3)
			clk.SetTime(tt.now)

			require.Equal(tt.want, dc.GetLastDaysCount(3))
			require.Same(dc.buckets[0], dc.today.Load())
			require.Equal(tt.wantLastUpdateDate, dc.lastUpdateDate)
		})
	}
}

func TestDateCounterGetLastDaysCountReturnsCopy(t *testing.T) {
	require := require.New(t)

	clk := clocktesting.NewFakeClock(time.Date(2026, time.May, 8, 12, 30, 0, 0, time.Local))
	dc := newStandardDateCounterWithClock(3, clk)
	setBucketCounts(dc, 10, 7, 3)

	counts := dc.GetLastDaysCount(2)
	require.Equal([]int64{10, 7}, counts)

	counts[0] = 100
	require.Equal([]int64{10, 7}, dc.GetLastDaysCount(2))
}

func TestDateCounterClear(t *testing.T) {
	require := require.New(t)

	dc := newStandardDateCounter(3)
	setBucketCounts(dc, 10, 7, 3)

	dc.Clear()

	require.Equal([]int64{0, 0, 0}, dc.GetLastDaysCount(3))
}

func TestDateCounterConcurrentAccess(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, time.May, 8, 12, 30, 0, 0, time.Local))
	dc := newStandardDateCounterWithClock(3, clk)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				dc.Inc(1)
				dc.Dec(1)
				_ = dc.TodayCount()
				_ = dc.GetLastDaysCount(3)
				_ = dc.Snapshot()
				dc.Clear()
			}
		})
	}
	wg.Wait()
}

func TestDateCounterCalendarDaysAcrossDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	midnightLoc, err := time.LoadLocation("America/Sao_Paulo")
	require.NoError(t, err)
	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		want  []int64
	}{
		{
			name:  "spring next day",
			start: time.Date(2026, time.March, 8, 12, 0, 0, 0, loc),
			end:   time.Date(2026, time.March, 9, 12, 0, 0, 0, loc),
			want:  []int64{0, 10, 0},
		},
		{
			name:  "spring two days",
			start: time.Date(2026, time.March, 8, 12, 0, 0, 0, loc),
			end:   time.Date(2026, time.March, 10, 12, 0, 0, 0, loc),
			want:  []int64{0, 0, 10},
		},
		{
			name:  "spring retention expiry",
			start: time.Date(2026, time.March, 8, 12, 0, 0, 0, loc),
			end:   time.Date(2026, time.March, 11, 12, 0, 0, 0, loc),
			want:  []int64{0, 0, 0},
		},
		{
			name:  "fall next day",
			start: time.Date(2026, time.November, 1, 12, 0, 0, 0, loc),
			end:   time.Date(2026, time.November, 2, 12, 0, 0, 0, loc),
			want:  []int64{0, 10, 0},
		},
		{
			name:  "skipped midnight",
			start: time.Date(2018, time.November, 3, 12, 0, 0, 0, midnightLoc),
			end:   time.Date(2018, time.November, 4, 12, 0, 0, 0, midnightLoc),
			want:  []int64{0, 10, 0},
		},
		{
			name:  "day after skipped midnight",
			start: time.Date(2018, time.November, 4, 12, 0, 0, 0, midnightLoc),
			end:   time.Date(2018, time.November, 5, 12, 0, 0, 0, midnightLoc),
			want:  []int64{0, 10, 0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clocktesting.NewFakeClock(tt.start)
			dc := newStandardDateCounterWithClock(3, clk)
			dc.Inc(10)
			clk.SetTime(tt.end)
			require.Equal(t, tt.want[0], dc.TodayCount())
			require.Equal(t, tt.want, dc.GetLastDaysCount(3))
		})
	}
}

func TestDateCounterSameDayWithoutLock(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, time.May, 8, 0, 0, 0, 0, time.UTC))
	dc := newStandardDateCounterWithClock(3, clk)
	dc.mu.Lock()
	defer dc.mu.Unlock()

	result := make(chan int64, 1)
	go func() {
		dc.Inc(10)
		clk.Step(24*time.Hour - time.Nanosecond)
		dc.Dec(3)
		result <- dc.TodayCount()
	}()
	select {
	case count := <-result:
		require.EqualValues(t, 7, count)
	case <-time.After(2 * time.Second):
		t.Fatal("same-day operations blocked on the counter lock")
	}
}

func TestDateCounterConcurrentRollover(t *testing.T) {
	midnight := time.Date(2026, time.May, 9, 0, 0, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(midnight.Add(-time.Nanosecond))
	dc := newStandardDateCounterWithClock(2, clk)

	// Force the gap between loading yesterday's pointer and adding to it.
	loaded, rotated := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		b := dc.today.Load()
		close(loaded)
		<-rotated
		b.count.Add(1)
	})
	<-loaded
	const workers, increments = 8, 1000
	var ready sync.WaitGroup
	ready.Add(workers)
	for range workers {
		wg.Go(func() {
			dc.Inc(1)
			ready.Done()
			for range increments - 1 {
				dc.Inc(1)
			}
		})
	}
	ready.Wait()
	clk.SetTime(midnight)
	dc.Inc(1)
	close(rotated)
	wg.Wait()

	counts := dc.GetLastDaysCount(2)
	require.GreaterOrEqual(t, counts[1], int64(workers+1))
	require.Positive(t, counts[0])
	require.EqualValues(t, workers*increments+2, counts[0]+counts[1])
}

func TestDateCounterClockSkewAndLocationChange(t *testing.T) {
	now := time.Date(2026, time.May, 8, 12, 0, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(now)
	dc := newStandardDateCounterWithClock(2, clk)
	dc.Inc(5)
	today, date := dc.today.Load(), dc.lastUpdateDate

	for _, other := range []time.Time{now.Add(-24 * time.Hour), now.In(time.FixedZone("east", 3600))} {
		clk.SetTime(other)
		dc.Inc(3)
		dc.Dec(1)
		require.Same(t, today, dc.today.Load())
		require.Same(t, today, dc.buckets[0])
		require.Equal(t, date, dc.lastUpdateDate)
	}
	clk.SetTime(now)
	require.Equal(t, []int64{9, 0}, dc.GetLastDaysCount(2))
}

func TestDateCounterSnapshotRotatesFirst(t *testing.T) {
	now := time.Date(2026, time.May, 8, 12, 0, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(now)
	dc := newStandardDateCounterWithClock(3, clk)
	setBucketCounts(dc, 10, 7, 3)
	clk.SetTime(now.AddDate(0, 0, 1))
	snapshot := dc.Snapshot().(*StandardDateCounter)
	require.Equal(t, time.Date(2026, time.May, 9, 0, 0, 0, 0, time.UTC), dc.lastUpdateDate)
	require.Equal(t, dc.lastUpdateDate, snapshot.lastUpdateDate)
	today := snapshot.today.Load()
	require.Same(t, snapshot.buckets[0], today)
	y, m, d := clk.Now().Date()
	require.Equal(t, y, today.year)
	require.Equal(t, m, today.month)
	require.Equal(t, d, today.day)
	for i, b := range dc.buckets {
		require.NotSame(t, b, snapshot.buckets[i])
	}
	dc.Clear()
	dc.Inc(6)
	require.Equal(t, []int64{0, 10, 7}, snapshot.GetLastDaysCount(3))
	snapshot.Inc(1)
	require.Equal(t, []int64{6, 0, 0}, dc.GetLastDaysCount(3))
}

func BenchmarkDateCounterIncParallel(b *testing.B) {
	dc := NewDateCounter(7)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			dc.Inc(1)
		}
	})
}

func BenchmarkDateCounterInc(b *testing.B) {
	dc := NewDateCounter(7)
	b.ReportAllocs()
	for b.Loop() {
		dc.Inc(1)
	}
}

package nathole

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestAnalyzerUsesClockForRecordTimestamps(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	analyzer := newAnalyzerWithClock(time.Hour, clk)
	clientFeature := &NatFeature{NatType: EasyNAT, Behavior: BehaviorNoChange}
	visitorFeature := &NatFeature{NatType: EasyNAT, Behavior: BehaviorNoChange}

	mode, index, _, _ := analyzer.GetRecommandBehaviors("key", clientFeature, visitorFeature)
	require.Equal(start, analyzer.records["key"].lastUpdateTime)

	updatedAt := start.Add(time.Minute)
	clk.SetTime(updatedAt)
	analyzer.ReportSuccess("key", mode, index)
	require.Equal(updatedAt, analyzer.records["key"].lastUpdateTime)

	clk.SetTime(start.Add(2 * time.Hour))
	count, total := analyzer.Clean()
	require.Equal(1, count)
	require.Equal(1, total)
	require.Empty(analyzer.records)
}

func TestAnalyzerCleanBoundaryAndConcurrentAccess(t *testing.T) {
	t.Run("expiration boundary", func(t *testing.T) {
		require := require.New(t)
		start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
		clk := clocktesting.NewFakeClock(start)
		analyzer := newAnalyzerWithClock(time.Hour, clk)
		feature := &NatFeature{NatType: EasyNAT, Behavior: BehaviorNoChange}

		analyzer.GetRecommandBehaviors("expired", feature, feature)
		mode, index, _, _ := analyzer.GetRecommandBehaviors("fresh", feature, feature)

		clk.SetTime(start.Add(time.Hour))
		count, total := analyzer.Clean()
		require.Equal(0, count)
		require.Equal(2, total)

		analyzer.ReportSuccess("fresh", mode, index)
		clk.SetTime(start.Add(time.Hour + time.Nanosecond))
		count, total = analyzer.Clean()
		require.Equal(1, count)
		require.Equal(2, total)
		require.NotContains(analyzer.records, "expired")
		require.Contains(analyzer.records, "fresh")
	})

	t.Run("concurrent Clean with GetRecommandBehaviors and ReportSuccess", func(t *testing.T) {
		start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
		clk := clocktesting.NewFakeClock(start)
		analyzer := newAnalyzerWithClock(time.Second, clk)
		feature := &NatFeature{NatType: EasyNAT, Behavior: BehaviorNoChange}
		keys := []string{"k1", "k2", "k3"}

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := range 500 {
				key := keys[i%len(keys)]
				mode, index, _, _ := analyzer.GetRecommandBehaviors(key, feature, feature)
				analyzer.ReportSuccess(key, mode, index)
			}
		}()
		go func() {
			defer wg.Done()
			for i := range 500 {
				analyzer.ReportSuccess(keys[i%len(keys)], DetectMode0, 0)
			}
		}()
		go func() {
			defer wg.Done()
			for range 500 {
				clk.Step(500 * time.Millisecond)
				analyzer.Clean()
			}
		}()
		wg.Wait()
	})
}

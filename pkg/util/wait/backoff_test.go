package wait

import (
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestFastBackoffManagerUsesClock(t *testing.T) {
	require := require.New(t)

	start := time.Date(2026, time.May, 8, 12, 30, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(start)
	backoff := newFastBackoffManagerWithClock(FastBackoffOptions{
		Duration: time.Second,
	}, clk).(*fastBackoffImpl)

	require.Equal(time.Second, backoff.Backoff(0, false))
	require.Equal(start, backoff.lastCalledTime)

	next := start.Add(time.Minute)
	clk.SetTime(next)
	require.Equal(time.Second, backoff.Backoff(time.Second, false))
	require.Equal(next, backoff.lastCalledTime)
}

func TestFastBackoffJitter(t *testing.T) {
	for _, tc := range []struct {
		name        string
		options     FastBackoffOptions
		baseSeconds []int
	}{
		{
			name:        "login",
			options:     FastBackoffOptions{Duration: time.Second, Factor: 2, Jitter: 0.1, MaxDuration: 20 * time.Second},
			baseSeconds: []int{2, 4, 8, 16, 20},
		},
		{
			name: "heartbeat",
			options: FastBackoffOptions{
				Duration:           30 * time.Second,
				InitDurationIfFail: time.Second,
				Factor:             2,
				Jitter:             0.1,
				MaxDuration:        30 * time.Second,
			},
			baseSeconds: []int{2, 4, 8, 16, 30},
		},
		{
			name:        "zero factor",
			options:     FastBackoffOptions{Duration: time.Second, Jitter: 0.1},
			baseSeconds: []int{1},
		},
		{
			name:        "unit factor",
			options:     FastBackoffOptions{Duration: time.Second, Factor: 1, Jitter: 0.1},
			baseSeconds: []int{1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backoff := NewFastBackoffManager(tc.options).(*fastBackoffImpl)
			delay := backoff.Backoff(0, false)
			require.Equal(t, tc.options.Duration, delay)
			var varied bool
			for i := range 64 {
				base := time.Duration(tc.baseSeconds[min(i, len(tc.baseSeconds)-1)]) * time.Second
				previous := delay
				delay = backoff.Backoff(previous, true)
				require.Equal(t, base, backoff.baseDuration)
				require.GreaterOrEqual(t, delay, base)
				require.Less(t, delay, base+base/10)
				if i >= len(tc.baseSeconds) && delay != previous {
					varied = true
				}
			}
			require.True(t, varied, "jitter should vary even when the base stops growing")
		})
	}
}

func TestFastBackoffFailureAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial time.Duration
		first   time.Duration
		retry   time.Duration
	}{
		{"previous duration", 0, 6 * time.Second, 10 * time.Second},
		{"initial duration", time.Second, 2 * time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backoff := NewFastBackoffManager(FastBackoffOptions{
				Duration:           30 * time.Second,
				InitDurationIfFail: tc.initial,
				Factor:             2,
			}).(*fastBackoffImpl)
			first := backoff.Backoff(3*time.Second, true)
			require.Equal(t, tc.first, first)
			second := backoff.Backoff(first, true)
			require.Equal(t, 2*first, second)
			require.Equal(t, 2, backoff.consecutiveErrCount)
			require.Equal(t, 30*time.Second, backoff.Backoff(second, false))
			require.Zero(t, backoff.consecutiveErrCount)
			require.Zero(t, backoff.baseDuration)
			require.Equal(t, tc.retry, backoff.Backoff(5*time.Second, true))
			require.Equal(t, 14*time.Second, backoff.Backoff(7*time.Second, true))
		})
	}
}

func TestFastBackoffFactor(t *testing.T) {
	const large = time.Duration(math.MaxInt64/2 + 1)
	for _, tc := range []struct {
		name        string
		factor      float64
		previous    time.Duration
		maxDuration time.Duration
		want        time.Duration
	}{
		{"default seed", 2, 0, 0, 2 * time.Second},
		{"negative factor", -1, time.Second, 0, time.Second},
		{"zero factor still capped", 0, 2 * time.Second, time.Second, time.Second},
		{"unit factor preserves precision", 1, large + 1, 0, large + 1},
		{"capped overflow", 2, large, time.Minute, time.Minute},
		{"uncapped overflow", 2, large, 0, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backoff := NewFastBackoffManager(FastBackoffOptions{
				Factor:      tc.factor,
				MaxDuration: tc.maxDuration,
			})
			require.Equal(t, tc.want, backoff.Backoff(tc.previous, true))
		})
	}
	require.Equal(t, time.Duration(math.MaxInt64), Jitter(math.MaxInt64, 0.1))
}

func TestFastRetryWindow(t *testing.T) {
	start := time.Unix(0, 0)
	clk := clocktesting.NewFakeClock(start)
	backoff := newFastBackoffManagerWithClock(FastBackoffOptions{
		Duration:        time.Second,
		Factor:          2,
		Jitter:          0.1,
		MaxDuration:     20 * time.Second,
		FastRetryCount:  3,
		FastRetryDelay:  200 * time.Millisecond,
		FastRetryWindow: time.Minute,
		FastRetryJitter: 0.5,
	}, clk)

	var delay time.Duration
	check := func(low, high time.Duration) {
		t.Helper()
		delay = backoff.Backoff(delay, true)
		require.GreaterOrEqual(t, delay, low)
		require.Less(t, delay, high)
	}
	var jittered bool
	for range 3 {
		check(200*time.Millisecond, 300*time.Millisecond)
		jittered = jittered || delay > 200*time.Millisecond
		clk.Step(time.Second)
	}
	require.True(t, jittered, "fast retries should include jitter")
	check(400*time.Millisecond, 440*time.Millisecond)
	clk.SetTime(start.Add(time.Minute - time.Nanosecond))
	check(800*time.Millisecond, 880*time.Millisecond)
	clk.SetTime(start.Add(time.Minute))
	check(200*time.Millisecond, 300*time.Millisecond)
	// Recovery resets exponential backoff, but does not refill the window.
	delay = backoff.Backoff(delay, false)
	for range 2 {
		check(200*time.Millisecond, 300*time.Millisecond)
	}
	check(400*time.Millisecond, 440*time.Millisecond)
	// A long-lived connection can outlast a partially used window.
	clk.Step(time.Hour)
	check(200*time.Millisecond, 300*time.Millisecond)
	clk.Step(time.Hour)
	for range 3 {
		check(200*time.Millisecond, 300*time.Millisecond)
	}
	check(400*time.Millisecond, 440*time.Millisecond)
}

func TestFastRetryWithoutWindow(t *testing.T) {
	backoff := NewFastBackoffManager(FastBackoffOptions{
		Factor:         2,
		FastRetryCount: 1,
		FastRetryDelay: time.Second,
	})
	fast := backoff.Backoff(0, true)
	require.GreaterOrEqual(t, fast, time.Second)
	require.Less(t, fast, 2*time.Second)
	require.Equal(t, 2*time.Second, backoff.Backoff(fast, true))
}

func TestBackoffUntilFirstFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backoff := NewFastBackoffManager(FastBackoffOptions{
			Duration:        time.Second,
			FastRetryCount:  1,
			FastRetryDelay:  200 * time.Millisecond,
			FastRetryJitter: 0.5,
			FastRetryWindow: time.Minute,
		})
		start := time.Now()
		calls := 0
		BackoffUntil(func() (bool, error) {
			calls++
			return calls == 2, errors.New("failed")
		}, backoff, true, nil)
		require.Equal(t, 2, calls)
		require.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond)
		require.Less(t, time.Since(start), 300*time.Millisecond)
	})
}

func TestBackoffUntilTiming(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sliding bool
		short   time.Duration
		long    time.Duration
	}{
		{"sliding", true, 1250 * time.Millisecond, time.Hour + time.Second},
		{"non-sliding", false, time.Second, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var starts []time.Time
				BackoffUntil(func() (bool, error) {
					starts = append(starts, time.Now())
					switch len(starts) {
					case 1:
						time.Sleep(250 * time.Millisecond)
					case 2:
						time.Sleep(time.Hour)
					default:
						return true, nil
					}
					return false, nil
				}, BackoffFunc(func(time.Duration, bool) time.Duration {
					return time.Second
				}), tc.sliding, nil)
				require.Len(t, starts, 3)
				require.Equal(t, start, starts[0])
				require.Equal(t, tc.short, starts[1].Sub(starts[0]))
				require.Equal(t, tc.long, starts[2].Sub(starts[1]))
			})
		})
	}
}

func TestBackoffUntilCallsAndNonPositiveDelays(t *testing.T) {
	type call struct {
		runs     int
		previous time.Duration
		failed   bool
	}
	for _, tc := range []struct {
		name    string
		sliding bool
		want    []call
	}{
		{"sliding", true, []call{{1, 0, true}, {2, -time.Second, false}}},
		{"non-sliding", false, []call{{0, 0, false}, {1, -time.Second, true}, {2, 0, false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				runs := 0
				var calls []call
				BackoffUntil(func() (bool, error) {
					runs++
					if runs == 1 {
						return false, errors.New("failed")
					}
					return runs == 3, nil
				}, BackoffFunc(func(previous time.Duration, failed bool) time.Duration {
					calls = append(calls, call{runs, previous, failed})
					if len(calls) == 1 {
						return -time.Second
					}
					return 0
				}), tc.sliding, nil)
				require.Equal(t, tc.want, calls)
				require.Equal(t, 3, runs)
				require.Zero(t, time.Since(start))
			})
		})
	}
}

func TestBackoffUntilStop(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sliding     bool
		stopAfter   time.Duration
		wantElapsed time.Duration
		runs        int
		backoffs    int
	}{
		{"sliding/already closed", true, 0, 0, 0, 0},
		{"non-sliding/already closed", false, 0, 0, 0, 0},
		{"sliding/during callback", true, time.Second, 2 * time.Second, 1, 0},
		{"non-sliding/during callback", false, time.Second, 2 * time.Second, 1, 1},
		{"sliding/during wait", true, 3 * time.Second, 3 * time.Second, 1, 1},
		{"non-sliding/during wait", false, 3 * time.Second, 3 * time.Second, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stop := make(chan struct{})
				if tc.stopAfter == 0 {
					close(stop)
				} else {
					time.AfterFunc(tc.stopAfter, func() { close(stop) })
				}
				start := time.Now()
				runs, backoffs := 0, 0
				BackoffUntil(func() (bool, error) {
					runs++
					time.Sleep(2 * time.Second)
					return runs > 1, nil
				}, BackoffFunc(func(time.Duration, bool) time.Duration {
					backoffs++
					return time.Hour
				}), tc.sliding, stop)
				require.Equal(t, tc.runs, runs)
				require.Equal(t, tc.backoffs, backoffs)
				require.Equal(t, tc.wantElapsed, time.Since(start))
			})
		})
	}
}

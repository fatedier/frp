// Copyright 2023 The frp Authors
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

package wait

import (
	"math"
	"math/rand/v2"
	"time"

	"k8s.io/utils/clock"

	"github.com/fatedier/frp/pkg/util/util"
)

type BackoffFunc func(previousDuration time.Duration, previousConditionError bool) time.Duration

func (f BackoffFunc) Backoff(previousDuration time.Duration, previousConditionError bool) time.Duration {
	return f(previousDuration, previousConditionError)
}

type BackoffManager interface {
	Backoff(previousDuration time.Duration, previousConditionError bool) time.Duration
}

type FastBackoffOptions struct {
	Duration           time.Duration
	Factor             float64 // Non-positive factors leave the base unchanged.
	Jitter             float64
	MaxDuration        time.Duration // Caps the base before jitter is applied.
	InitDurationIfFail time.Duration

	// The first FastRetryCount failures in each window use FastRetryDelay.
	// The first failure starts the window. A non-positive window never renews.
	FastRetryCount  int
	FastRetryDelay  time.Duration
	FastRetryJitter float64
	FastRetryWindow time.Duration
}

type fastBackoffImpl struct {
	options FastBackoffOptions
	clock   clock.PassiveClock

	lastCalledTime      time.Time
	consecutiveErrCount int
	baseDuration        time.Duration
	lastDelay           time.Duration

	fastRetryCutoffTime     time.Time
	countsInFastRetryWindow int
}

func NewFastBackoffManager(options FastBackoffOptions) BackoffManager {
	return newFastBackoffManagerWithClock(options, clock.RealClock{})
}

func newFastBackoffManagerWithClock(options FastBackoffOptions, clk clock.PassiveClock) BackoffManager {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &fastBackoffImpl{
		options: options,
		clock:   clk,
	}
}

func (f *fastBackoffImpl) Backoff(previousDuration time.Duration, previousConditionError bool) time.Duration {
	now := f.clock.Now()
	f.lastCalledTime = now

	if !previousConditionError {
		f.consecutiveErrCount = 0
		f.baseDuration = 0
		f.lastDelay = 0
		return f.options.Duration
	}
	f.consecutiveErrCount++

	if f.options.FastRetryCount > 0 {
		if f.options.FastRetryWindow > 0 && !now.Before(f.fastRetryCutoffTime) {
			f.fastRetryCutoffTime = now.Add(f.options.FastRetryWindow)
			f.countsInFastRetryWindow = 0
		}
		if f.countsInFastRetryWindow < f.options.FastRetryCount {
			f.countsInFastRetryWindow++
			f.baseDuration = f.options.FastRetryDelay
			f.lastDelay = Jitter(f.baseDuration, f.options.FastRetryJitter)
			return f.lastDelay
		}
	}

	f.baseDuration = f.nextBaseDuration(previousDuration)
	f.lastDelay = f.baseDuration
	if f.options.Jitter > 0 {
		f.lastDelay = Jitter(f.baseDuration, f.options.Jitter)
	}
	return f.lastDelay
}

func (f *fastBackoffImpl) nextBaseDuration(previousDuration time.Duration) time.Duration {
	// BackoffUntil feeds back the jittered delay. Only a different, nonzero
	// duration from a direct caller overrides the stored base during a retry.
	base := f.baseDuration
	if f.consecutiveErrCount == 1 {
		base = util.EmptyOr(f.options.InitDurationIfFail, previousDuration)
	} else if previousDuration != 0 && previousDuration != f.lastDelay {
		base = previousDuration
	}
	base = util.EmptyOr(base, time.Second)

	if factor := f.options.Factor; factor > 0 && factor != 1 {
		scaled := float64(base) * factor
		if scaled >= math.MaxInt64 {
			base = math.MaxInt64
		} else {
			base = time.Duration(scaled)
		}
	}
	if f.options.MaxDuration > 0 {
		return min(base, f.options.MaxDuration)
	}
	return base
}

// BackoffUntil runs f until it reports done or stopCh closes. A sliding
// interval starts after f returns. A non-sliding interval includes f's runtime.
func BackoffUntil(f func() (bool, error), backoff BackoffManager, sliding bool, stopCh <-chan struct{}) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	var delay time.Duration
	var previousError bool
	startTimer := func() bool {
		select {
		case <-stopCh:
			return false
		default:
		}

		delay = backoff.Backoff(delay, previousError)
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		return true
	}

	for {
		if !sliding && !startTimer() {
			return
		}
		select {
		case <-stopCh:
			return
		default:
		}

		done, err := f()
		if done {
			return
		}
		previousError = err != nil

		if sliding && !startTimer() {
			return
		}
		select {
		case <-stopCh:
			return
		case <-timer.C:
		}
	}
}

// Jitter returns a time.Duration between duration and duration + maxFactor *
// duration.
//
// This allows clients to avoid converging on periodic behavior. If maxFactor
// is 0.0, a suggested default value will be chosen.
func Jitter(duration time.Duration, maxFactor float64) time.Duration {
	if maxFactor <= 0.0 {
		maxFactor = 1.0
	}
	extra := rand.Float64() * maxFactor * float64(duration)
	if duration > 0 && extra >= float64(math.MaxInt64-duration) {
		return math.MaxInt64
	}
	return duration + time.Duration(extra)
}

func Until(f func(), period time.Duration, stopCh <-chan struct{}) {
	ff := func() (bool, error) {
		f()
		return false, nil
	}
	BackoffUntil(ff, BackoffFunc(func(time.Duration, bool) time.Duration {
		return period
	}), true, stopCh)
}

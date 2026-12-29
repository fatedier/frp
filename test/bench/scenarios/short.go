package scenarios

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

const workers = 32

func roundTrip(ctx context.Context, target string) error {
	c, err := dial(ctx, target, 3*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.Write(payload[:echoSize]); err != nil {
		return err
	}
	var reply [echoSize]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		return err
	}
	if !bytes.Equal(payload[:echoSize], reply[:]) {
		return fmt.Errorf("invalid echo payload")
	}
	return nil
}

type results struct {
	latencies []time.Duration
	failures  int
	examples  []string
}

func requests(ctx context.Context, d time.Duration, request func() error) (results, time.Duration) {
	// Each worker owns its counters and latency slice during the timed run.
	var wg sync.WaitGroup
	var local [workers]results
	start := time.Now()
	end := start.Add(d)
	for i := range local {
		w := &local[i]
		wg.Go(func() {
			for ctx.Err() == nil {
				now := time.Now()
				if !now.Before(end) {
					return
				}
				err := request()
				if err == nil {
					w.latencies = append(w.latencies, time.Since(now))
				} else {
					w.failures++
					if len(w.examples) == 0 {
						w.examples = append(w.examples, err.Error())
					}
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	var all results
	for _, w := range local {
		all.latencies = append(all.latencies, w.latencies...)
		all.failures += w.failures
		if len(all.examples) < 5 {
			all.examples = append(all.examples, w.examples...)
		}
	}
	return all, elapsed
}

// Use nearest-rank percentiles of successful, complete requests.
func percentile(sorted []time.Duration, pct int) float64 {
	return float64(sorted[(len(sorted)*pct-1)/100]) / float64(time.Millisecond)
}

func measureRequests(ctx context.Context, p *runner.Pair, d time.Duration, s *runner.Sample, unit string, request func() error) error {
	warm, _ := requests(ctx, warmup, request)
	s.Raw["warmup_errors"] = warm.failures
	before, err := p.CPU(ctx)
	if err != nil {
		return err
	}
	r, elapsed := requests(ctx, d, request)
	if err := p.AddCPU(ctx, before, s.Metrics); err != nil {
		return err
	}
	return r.record(s, unit, elapsed)
}

func (r results) record(s *runner.Sample, unit string, elapsed time.Duration) error {
	n := len(r.latencies)
	if n == 0 {
		return fmt.Errorf("%s: no successful requests (%d errors: %v)", s.Case, r.failures, r.examples)
	}
	slices.Sort(r.latencies)
	s.Elapsed = elapsed
	s.Raw["successes"], s.Raw["errors"], s.Raw["error_examples"] = n, r.failures, r.examples
	s.Raw["sorted_latencies_ns"] = r.latencies
	s.Metrics[unit] = float64(n) / elapsed.Seconds()
	s.Metrics["err-rate"] = float64(r.failures) / float64(n+r.failures)
	for _, pct := range []int{50, 95, 99} {
		s.Metrics[fmt.Sprintf("p%d-ms", pct)] = percentile(r.latencies, pct)
	}
	return nil
}

func short(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	backend, err := listen(ctx, "127.0.0.1:0", echo)
	if err != nil {
		return nil, err
	}
	defer backend.close()
	samples := make([]runner.Sample, 0, 2)
	for _, pool := range []int{16, 0} {
		t := runner.Transport{Mux: true, Pool: pool}
		s := sample(fmt.Sprintf("pool%d", pool), t, d)
		s.Params["workers"], s.Params["warmup"] = workers, warmup.String()
		s.Params["request_bytes"], s.Params["response_bytes"] = echoSize, echoSize
		if pool == 0 {
			// ClientTransportConfig.Complete defaults zero to one in this revision.
			s.Params["pool_note"] = "Configured 0. This checkout's frpc defaults 0 to 1. External binaries may differ."
		}
		err := b.WithPair(ctx, t, backend.port, func(ctx context.Context, p *runner.Pair) error {
			return measureRequests(ctx, p, d, &s, "conn/s", func() error {
				return roundTrip(ctx, p.Target)
			})
		})
		if err != nil {
			return nil, err
		}
		samples = append(samples, s)
	}
	return samples, nil
}

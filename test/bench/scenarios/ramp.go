package scenarios

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

const window = 200 * time.Millisecond

type rampResult struct {
	Elapsed time.Duration
	Bytes   uint64
	Windows []float64
}

// RunRampLoad runs on frps loopback. Bucket verified bytes by arrival time,
// starting at the request and retaining empty windows during initial delay.
func RunRampLoad(ctx context.Context, target string, d time.Duration) error {
	c, err := dial(ctx, target, d+10*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	start := time.Now()
	if err := writeNumber(c, uint64(d)); err != nil {
		return err
	}
	var r rampResult
	r.Bytes, err = receive(c, blockSize, func() {
		i := int(time.Since(start) / window)
		for len(r.Windows) <= i {
			r.Windows = append(r.Windows, 0)
		}
		r.Windows[i] += blockSize
	})
	if err != nil {
		return err
	}
	r.Elapsed = time.Since(start)
	r.Windows = rates(r.Windows, r.Elapsed)
	return json.NewEncoder(os.Stdout).Encode(r)
}

func rates(buckets []float64, elapsed time.Duration) []float64 {
	// Drop a partial tail unless all data arrived there (a short smoke run
	// may spend more than one complete window establishing the stream).
	var measured float64
	for i, n := range buckets {
		width := min(window, elapsed-time.Duration(i)*window)
		if width < window && measured > 0 {
			return buckets[:i]
		}
		buckets[i] = n / 1e6 / width.Seconds()
		measured += n
	}
	return buckets
}

func rampStats(windows []float64, elapsed time.Duration) (float64, float64, error) {
	steady := windows[len(windows)*3/5:]
	var sum float64
	for _, v := range steady {
		sum += v
	}
	if sum <= 0 {
		return 0, 0, fmt.Errorf("no throughput in the steady window")
	}
	mean := sum / float64(len(steady))
	for i, v := range windows {
		if v >= 0.8*mean {
			return mean, min(elapsed, time.Duration(i+1)*window).Seconds(), nil
		}
	}
	return 0, 0, fmt.Errorf("ramp threshold not reached")
}

func ramp(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	samples := make([]runner.Sample, 0, 2)
	for _, rtt := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond} {
		t := runner.Transport{Mux: true, Pool: 1, RTT: rtt}
		s := sample("rtt"+rtt.String()+"/mux_plain", t, d)
		s.Params["rtt"], s.Params["streams"], s.Params["window"] = rtt.String(), 1, window.String()
		s.Params["steady"] = "mean of last 40% of windows"
		err := runner.WithNetem(ctx, rtt, func() error {
			const sourcePort = 19104
			return b.WithPair(ctx, t, sourcePort, func(ctx context.Context, p *runner.Pair) error {
				before, err := p.CPU(ctx)
				if err != nil {
					return err
				}
				data, err := runner.RampLoad(ctx, p.Target, d)
				if err != nil {
					return err
				}
				if err := p.AddCPU(ctx, before, s.Metrics); err != nil {
					return err
				}
				var r rampResult
				if err := json.Unmarshal(data, &r); err != nil {
					return err
				}
				s.Elapsed = r.Elapsed
				s.Raw["verified_bytes"], s.Raw["windows_MB_per_s"] = r.Bytes, r.Windows
				s.Metrics["MB/s"], s.Metrics["ramp80-s"], err = rampStats(r.Windows, r.Elapsed)
				return err
			})
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Case, err)
		}
		samples = append(samples, s)
	}
	return samples, nil
}

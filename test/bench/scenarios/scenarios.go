// Package scenarios contains the end-to-end cases. One Run is one repetition
// with fresh processes. Cases differing only in stream count share a pair.
package scenarios

import (
	"context"
	"fmt"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

type Scenario interface {
	Name() string
	RequiresLinux() bool
	RequiresNetem() bool
	Run(context.Context, runner.Binaries, time.Duration) ([]runner.Sample, error)
}

type scenario struct {
	name         string
	linux, netem bool
	run          func(context.Context, runner.Binaries, time.Duration) ([]runner.Sample, error)
}

func (s scenario) Name() string        { return s.name }
func (s scenario) RequiresLinux() bool { return s.linux }
func (s scenario) RequiresNetem() bool { return s.netem }
func (s scenario) Run(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	return s.run(ctx, b, d)
}

var All = []Scenario{
	scenario{"tcp-throughput", false, false, throughput},
	scenario{"rtt-ramp", true, true, ramp},
	scenario{"slow-stream-mem", false, false, slow},
	scenario{"short-conn-cps", true, false, short},
	scenario{"weak-net", true, true, weak},
	scenario{"http-qps", true, false, httpQPS},
	scenario{"udp-pps", true, false, udpPPS},
}

const warmup = 200 * time.Millisecond

func sample(name string, t runner.Transport, d time.Duration) runner.Sample {
	return runner.Sample{
		Case: name,
		Params: map[string]any{
			"tcp_mux": t.Mux, "encryption": t.Encrypt, "compression": t.Compress,
			"pool_count": t.Pool, "max_pool_count": 32, "duration": d.String(),
		},
		Metrics: make(map[string]float64),
		Raw:     make(map[string]any),
	}
}

func throughput(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	backend, err := listen(ctx, "127.0.0.1:0", sink(blockSize))
	if err != nil {
		return nil, err
	}
	defer backend.close()
	modes := []struct {
		name string
		t    runner.Transport
	}{
		{"mux_plain", runner.Transport{Mux: true, Pool: 1}},
		{"mux_encrypt", runner.Transport{Mux: true, Encrypt: true, Pool: 1}},
		{"mux_compress", runner.Transport{Mux: true, Compress: true, Pool: 1}},
		{"mux_encrypt+compress", runner.Transport{Mux: true, Encrypt: true, Compress: true, Pool: 1}},
		{"nomux_plain", runner.Transport{Pool: 1}},
	}
	samples := make([]runner.Sample, 0, 2*len(modes))
	for _, mode := range modes {
		err := b.WithPair(ctx, mode.t, backend.port, func(ctx context.Context, p *runner.Pair) error {
			for _, streams := range []int{1, 4} {
				s := sample(fmt.Sprintf("%s/streams%d", mode.name, streams), mode.t, d)
				s.Params["streams"], s.Params["warmup"] = streams, warmup.String()
				s.Params["block_bytes"] = blockSize
				if err := transfer(ctx, p, streams, d, &s); err != nil {
					return fmt.Errorf("%s: %w", s.Case, err)
				}
				samples = append(samples, s)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return samples, nil
}

func transfer(ctx context.Context, p *runner.Pair, streams int, d time.Duration, s *runner.Sample) error {
	for _, duration := range []time.Duration{warmup, d} {
		conns, closeAll, err := openStreams(ctx, p.Target, streams, blockSize, duration)
		if err != nil {
			return err
		}
		before, err := p.CPU(ctx)
		if err != nil {
			closeAll()
			return err
		}
		start := time.Now()
		n, err := push(conns, duration, 0, blockSize)
		s.Elapsed = time.Since(start)
		closeAll()
		if err != nil {
			return err
		}
		s.Raw["verified_bytes"] = n
		s.Metrics["MB/s"] = float64(n) / 1e6 / s.Elapsed.Seconds()
		if err := p.AddCPU(ctx, before, s.Metrics); err != nil {
			return err
		}
	}
	return nil
}

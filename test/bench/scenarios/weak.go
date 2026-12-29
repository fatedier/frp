package scenarios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

var weakProfiles = []runner.Netem{
	{RTT: 100 * time.Millisecond, Jitter: 5 * time.Millisecond, Loss: 0.5, Rate: "50mbit"},
	{RTT: 200 * time.Millisecond, Jitter: 10 * time.Millisecond, Loss: 1.5, Rate: "20mbit"},
}

type WeakResult struct {
	Elapsed, Connect, TTFB time.Duration
	Bytes                  uint64
}

// RunWeakLoad runs inside the server namespace. The TCP dial is local to
// frps. The duration request and the first verified block cross the tunnel.
func RunWeakLoad(ctx context.Context, target string, d time.Duration) (WeakResult, error) {
	var r WeakResult
	dialer := net.Dialer{Timeout: d + 20*time.Second}
	start := time.Now()
	c, err := dialer.DialContext(ctx, "tcp4", target)
	if err != nil {
		return r, err
	}
	r.Connect = time.Since(start)
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := c.SetDeadline(time.Now().Add(d + 20*time.Second)); err != nil {
		return r, err
	}
	start = time.Now()
	if err := writeNumber(c, uint64(d)); err != nil {
		return r, err
	}
	// Allow extra time for the first block on a lossy link. Then stop at
	// the measurement boundary so queued source writes cannot add a long
	// drain period. Count only complete blocks verified by receive.
	var deadlineErr error
	_, err = receive(c, blockSize, func() {
		if r.Bytes == 0 {
			r.TTFB = time.Since(start)
			deadlineErr = c.SetReadDeadline(start.Add(d))
		}
		r.Bytes += blockSize
	})
	r.Elapsed = time.Since(start)
	if deadlineErr != nil {
		return r, deadlineErr
	}
	if errors.Is(err, os.ErrDeadlineExceeded) && r.Bytes > 0 && r.Elapsed >= d {
		err = nil
	}
	return r, err
}

func weakSample(n runner.Netem, t runner.Transport, d time.Duration) runner.Sample {
	name := fmt.Sprintf("rtt%s_loss%gpct/%s", n.RTT, 2*n.Loss, t.Protocol)
	s := sample(name, t, d)
	if t.Protocol == "quic" {
		delete(s.Params, "tcp_mux")
	}
	s.Params["protocol"], s.Params["streams"] = t.Protocol, 1
	s.Params["rtt"], s.Params["delay_per_end"] = n.RTT.String(), (n.RTT / 2).String()
	s.Params["jitter_per_end"], s.Params["rate_per_end"] = n.Jitter.String(), n.Rate
	s.Params["loss_pct_per_end"], s.Params["loss_pct_approx_rt"] = n.Loss, 2*n.Loss
	s.Params["block_bytes"] = blockSize
	return s
}

func (r WeakResult) record(s *runner.Sample) error {
	if r.Bytes == 0 || r.Elapsed <= 0 {
		return errors.New("no verified weak-net transfer")
	}
	s.Elapsed = r.Elapsed
	s.Raw["verified_bytes"] = r.Bytes
	s.Metrics["MB/s"] = float64(r.Bytes) / 1e6 / r.Elapsed.Seconds()
	s.Metrics["connect-ms"] = float64(r.Connect) / float64(time.Millisecond)
	s.Metrics["ttfb-ms"] = float64(r.TTFB) / float64(time.Millisecond)
	return nil
}

func weak(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	samples := make([]runner.Sample, 0, 6)
	for _, n := range weakProfiles {
		for _, protocol := range []string{"tcp", "kcp", "quic"} {
			t := runner.Transport{Protocol: protocol, Mux: protocol != "quic", Pool: 1, Netns: true}
			s := weakSample(n, t, d)
			err := runner.WithNetemConfig(ctx, n, func() error {
				const sourcePort = 19104
				return b.WithPair(ctx, t, sourcePort, func(ctx context.Context, p *runner.Pair) error {
					before, err := p.CPU(ctx)
					if err != nil {
						return err
					}
					data, err := runner.WeakLoad(ctx, p.Target, d)
					if err != nil {
						return err
					}
					if err := p.AddCPU(ctx, before, s.Metrics); err != nil {
						return err
					}
					var r WeakResult
					if err := json.Unmarshal(data, &r); err != nil {
						return err
					}
					return r.record(&s)
				})
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Case, err)
			}
			samples = append(samples, s)
		}
	}
	return samples, nil
}

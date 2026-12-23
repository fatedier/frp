package scenarios

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

func TestWeakProfiles(t *testing.T) {
	want := []struct {
		name, rtt, delay, jitter, rate string
		loss                           float64
	}{
		{"rtt100ms_loss1pct", "100ms", "50ms", "5ms", "50mbit", 0.5},
		{"rtt200ms_loss3pct", "200ms", "100ms", "10ms", "20mbit", 1.5},
	}
	if len(weakProfiles) != len(want) {
		t.Fatal("unexpected profile count")
	}
	for i, n := range weakProfiles {
		w := want[i]
		for _, protocol := range []string{"tcp", "kcp", "quic"} {
			s := weakSample(n, runner.Transport{Protocol: protocol}, 4*time.Second)
			p := s.Params
			if s.Case != w.name+"/"+protocol || p["protocol"] != protocol || p["streams"] != 1 ||
				p["rtt"] != w.rtt || p["delay_per_end"] != w.delay || p["jitter_per_end"] != w.jitter ||
				p["loss_pct_per_end"] != w.loss || p["loss_pct_approx_rt"] != 2*w.loss || p["rate_per_end"] != w.rate {
				t.Errorf("incorrect profile %s: %v", s.Case, p)
			}
		}
	}
}

func TestWeakLoad(t *testing.T) {
	ctx := t.Context()
	const d = 30 * time.Millisecond
	b, err := listen(ctx, "127.0.0.1:0", func(c net.Conn) error {
		ns, err := readNumber(c)
		if err != nil || time.Duration(ns) != d {
			return fmt.Errorf("bad duration request")
		}
		_, err = send(c, d, 0, blockSize)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	r, err := RunWeakLoad(ctx, fmt.Sprintf("127.0.0.1:%d", b.port), d)
	if err != nil || r.Bytes < blockSize || r.Bytes%blockSize != 0 || r.Connect <= 0 ||
		r.TTFB <= 0 || r.TTFB > r.Elapsed || r.Elapsed < d {
		t.Fatalf("unexpected transfer: %+v, %v", r, err)
	}
}

func TestWeakMetrics(t *testing.T) {
	s := sample("test", runner.Transport{}, time.Second)
	r := WeakResult{Elapsed: 2 * time.Second, Connect: 500 * time.Microsecond, TTFB: 100 * time.Millisecond}
	if r.record(&s) == nil {
		t.Fatal("accepted a zero-byte transfer")
	}
	r.Bytes = 4e6
	if err := r.record(&s); err != nil || s.Metrics["MB/s"] != 2 || s.Metrics["connect-ms"] != 0.5 ||
		s.Metrics["ttfb-ms"] != 100 || s.Raw["verified_bytes"] != r.Bytes {
		t.Fatalf("incorrect weak-net metrics: %+v, %v", s, err)
	}
}

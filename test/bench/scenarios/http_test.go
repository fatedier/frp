package scenarios

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

func TestHTTPBackend(t *testing.T) {
	b, err := httpBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	tr := &http.Transport{MaxIdleConnsPerHost: workers}
	defer tr.CloseIdleConnections()
	target := fmt.Sprintf("127.0.0.1:%d", b.port)
	r, _ := requests(t.Context(), 30*time.Millisecond, func() error {
		return httpRoundTrip(t.Context(), tr, target)
	})
	if len(r.latencies) == 0 || r.failures != 0 {
		t.Fatalf("got %d successes, %d errors: %v", len(r.latencies), r.failures, r.examples)
	}
}

func TestHTTPConnections(t *testing.T) {
	for _, short := range []bool{false, true} {
		peers := make(chan string, 2)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "bench.local" || r.Proto != "HTTP/1.1" || r.Close != short {
				t.Errorf("unexpected request: host=%q protocol=%s close=%v", r.Host, r.Proto, r.Close)
			}
			peers <- r.RemoteAddr
			_, _ = io.WriteString(w, httpBody)
		}))
		defer s.Close()
		tr := &http.Transport{DisableKeepAlives: short}
		defer tr.CloseIdleConnections()
		for range 2 {
			if err := httpRoundTrip(t.Context(), tr, s.Listener.Addr().String()); err != nil {
				t.Fatal(err)
			}
		}
		first, second := <-peers, <-peers
		if reused := first == second; reused == short {
			t.Errorf("short=%v, connection reused=%v", short, reused)
		}
	}
}

func TestHTTPInvalidResponse(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{{404, httpBody}, {200, "wrong"}, {200, httpBody + "!"}} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		defer s.Close()
		tr := &http.Transport{DisableKeepAlives: true}
		if err := httpRoundTrip(t.Context(), tr, s.Listener.Addr().String()); err == nil {
			t.Errorf("accepted status %d and body %q", tc.status, tc.body)
		}
	}
}

func TestRequestMetrics(t *testing.T) {
	for _, unit := range []string{"conn/s", "req/s"} {
		s := sample("test", runner.Transport{}, time.Second)
		r := results{failures: 1}
		if r.record(&s, unit, time.Second) == nil {
			t.Fatal("accepted zero successes")
		}
		r.latencies = []time.Duration{4 * time.Millisecond, time.Millisecond, 2 * time.Millisecond}
		if err := r.record(&s, unit, time.Second); err != nil || s.Metrics[unit] != 3 || s.Metrics["err-rate"] != 0.25 ||
			s.Metrics["p50-ms"] != 2 || s.Metrics["p95-ms"] != 4 || s.Metrics["p99-ms"] != 4 {
			t.Fatalf("incorrect metrics: %v, %v", s.Metrics, err)
		}
	}
}

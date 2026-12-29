package metrics

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	const series = `metric{a="} foo \"bar",b="x y"}`
	got, err := Parse(strings.NewReader("# TYPE gauge gauge\n\n gauge 1.2e6\n" + series + " 1e-2 12345\n" +
		"counter_total\t-4\ninvalid NaN\nbad +Inf\nbad2 -Inf\ntruncated{\nother ???\n"))
	want := map[string]float64{"gauge": 1.2e6, series: 0.01, "counter_total": -4}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("Parse = %v, %v", got, err)
	}
}

func TestProcSeconds(t *testing.T) {
	const stat = "42 (a worker) with (parens)) S 1 2 3 4 5 6 7 8 9 10 123 27 991 992"
	got, err := procSeconds(stat, 100)
	if err != nil || got != 1.5 {
		t.Fatalf("CPU = %v, %v", got, err)
	}
	for _, s := range []string{"invalid", "42 (truncated) S 1", strings.Replace(stat, "123", "bad", 1)} {
		if _, err := procSeconds(s, 100); err == nil {
			t.Fatalf("accepted malformed stat %q", s)
		}
	}
	if _, err := procSeconds(stat, 0); err == nil {
		t.Fatal("accepted zero tick frequency")
	}
}

func TestPSSeconds(t *testing.T) {
	for s, want := range map[string]float64{
		"  0:02.54\n": 2.54, "02:03.25": 123.25, "01:02:03": 3723, "02-01:02:03": 176523,
	} {
		if got, err := psSeconds(s); err != nil || got != want {
			t.Errorf("%q = %v, %v, want %v", s, got, err, want)
		}
	}
	for _, s := range []string{"", "nan", "1:NaN", "2:60", "1-2:3", "1:2:3:4", "x:00"} {
		if _, err := psSeconds(s); err == nil {
			t.Errorf("accepted malformed ps time %q", s)
		}
	}
}

func TestProcessCPU(t *testing.T) {
	n, err := CPUSeconds(t.Context(), os.Getpid())
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if err != nil || n < 0 {
		t.Fatalf("reading own CPU: %v, %v", n, err)
	}
}

func TestScrapeAndPeak(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	reads := 0
	sampled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/healthz":
		case "/debug/pprof/heap":
			fmt.Fprint(w, "profile")
		case "/metrics":
			reads++
			if reads == 4 {
				close(sampled)
			}
			fmt.Fprintf(w, "go_memstats_alloc_bytes %d\ngo_memstats_heap_inuse_bytes %d\ngo_goroutines %d\n", reads, 100-reads, reads)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	e := Endpoint(srv.URL)
	if err := e.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s, err := e.Read(t.Context(), true); err != nil || s.AllocBytes != 2 || s.HeapInuseBytes != 98 {
		t.Fatalf("GC scrape = %+v, %v", s, err)
	}
	stop := e.StartPeak(t.Context(), 5*time.Millisecond)
	select {
	case <-sampled:
	case <-time.After(3 * time.Second):
		t.Error("sampling timed out")
	}
	peak, err := stop()
	if err != nil || peak.AllocBytes < 4 || peak.Goroutines < 4 || peak.HeapInuseBytes != 97 {
		t.Fatalf("peak = %+v, %v", peak, err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/healthz", "/metrics", "/debug/pprof/heap?gc=1", "/metrics"}
	if len(paths) < len(want) || !slices.Equal(paths[:len(want)], want) {
		t.Fatalf("requests = %v", paths)
	}
}

func TestMissingMetrics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "go_goroutines 12\ngo_memstats_alloc_bytes NaN\n")
	}))
	defer srv.Close()
	if err := Endpoint(srv.URL).Ready(t.Context()); err == nil {
		t.Fatal("missing metrics reported healthy")
	}
}

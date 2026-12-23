// Package metrics samples the two frp processes independently of the load generator.
package metrics

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Parse keeps finite samples, including the label block in each series key.
func Parse(r io.Reader) (map[string]float64, error) {
	values := make(map[string]float64)
	s := bufio.NewScanner(r)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		end := strings.IndexAny(line, "{ \t")
		if end < 0 {
			continue
		}
		if line[end] == '{' {
			// Label strings can contain spaces, braces and escaped quotes.
			quoted := false
			for end++; end < len(line); end++ {
				switch {
				case quoted && line[end] == '\\':
					end++
				case line[end] == '"':
					quoted = !quoted
				}
				if !quoted && end < len(line) && line[end] == '}' {
					end++
					break
				}
			}
		}
		if end >= len(line) {
			continue
		}
		rest := strings.Fields(line[end:])
		if len(rest) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(rest[0], 64)
		if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			values[line[:end]] = v
		}
	}
	return values, s.Err()
}

type Snapshot struct {
	AllocBytes     float64 `json:"alloc_bytes"`
	HeapInuseBytes float64 `json:"heap_inuse_bytes"`
	Goroutines     int     `json:"goroutines"`
}

type Endpoint string

func (e Endpoint) get(ctx context.Context, path string) (map[string]float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, string(e)+path, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", req.URL, resp.Status)
	}
	if path == "/metrics" {
		return Parse(resp.Body)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return nil, err
}

func (e Endpoint) Ready(ctx context.Context) error {
	if _, err := e.get(ctx, "/healthz"); err != nil {
		return err
	}
	_, err := e.Read(ctx, false)
	return err
}

func (e Endpoint) Read(ctx context.Context, gc bool) (Snapshot, error) {
	if gc {
		if _, err := e.get(ctx, "/debug/pprof/heap?gc=1"); err != nil {
			return Snapshot{}, err
		}
	}
	m, err := e.get(ctx, "/metrics")
	if err != nil {
		return Snapshot{}, err
	}
	for _, key := range []string{"go_memstats_alloc_bytes", "go_memstats_heap_inuse_bytes", "go_goroutines"} {
		if _, ok := m[key]; !ok {
			return Snapshot{}, fmt.Errorf("%s/metrics: missing finite %s", e, key)
		}
	}
	return Snapshot{m["go_memstats_alloc_bytes"], m["go_memstats_heap_inuse_bytes"], int(m["go_goroutines"])}, nil
}

// StartPeak samples immediately and then at each interval. The returned stop
// function waits for the last in-flight scrape and reports any sampling error.
func (e Endpoint) StartPeak(ctx context.Context, interval time.Duration) func() (Snapshot, error) {
	var peak Snapshot
	var err error
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			var s Snapshot
			s, err = e.Read(ctx, false)
			if err != nil {
				return
			}
			peak.AllocBytes = max(peak.AllocBytes, s.AllocBytes)
			peak.HeapInuseBytes = max(peak.HeapInuseBytes, s.HeapInuseBytes)
			peak.Goroutines = max(peak.Goroutines, s.Goroutines)
			select {
			case <-ctx.Done():
				err = ctx.Err()
				return
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() (Snapshot, error) {
		close(stop)
		<-done
		return peak, err
	}
}

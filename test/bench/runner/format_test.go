package runner

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestFormat(t *testing.T) {
	s := Summary{
		Started: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Count: 1,
		Environment: Environment{
			GOOS: "linux", GOARCH: "arm64", GoVersion: "go1.26.7", CPU: "model", CPUSource: "stat",
			Commit: "abcdef", Branch: "main", Version: "0.73.0", Mode: "docker", GOMAXPROCS: 4,
		},
		Samples: []Sample{
			{
				Scenario: "tcp-throughput", Case: "mux_plain/streams1", Iteration: 1, Elapsed: time.Second,
				Params: map[string]any{"tcp_mux": true}, Raw: map[string]any{"verified_bytes": 1.25e8},
				Metrics: map[string]float64{"MB/s": 125, "frpc-cpu-s": 0.5, "frps-cpu-s": 0.25},
			},
			{
				Scenario: "rtt-ramp", Case: "rtt50ms/mux_plain", Iteration: 1, Elapsed: 5 * time.Second,
				Metrics: map[string]float64{"MB/s": 45, "frpc-cpu-s": 1, "frps-cpu-s": 2, "ramp80-s": 0.8},
			},
			{
				Scenario: "slow-stream-mem", Case: "mux_plain/streams25", Iteration: 1, Elapsed: time.Second,
				Metrics: map[string]float64{
					"frps-peak-heap-MiB": 13, "frpc-peak-heap-MiB": 15, "frps-idle-heap-MiB": 4, "frpc-idle-heap-MiB": 5, "goroutine-leak": 0,
				},
			},
			{
				Scenario: "short-conn-cps", Case: "pool16", Iteration: 1, Elapsed: time.Second,
				Metrics: map[string]float64{"conn/s": 300, "err-rate": 0, "p50-ms": 1, "p95-ms": 3, "p99-ms": 4, "frps-cpu-s": 2, "frpc-cpu-s": 1},
			},
		},
	}
	out := filepath.Join(t.TempDir(), "sample.bench")
	summary := SummaryPath(out)
	if filepath.Base(summary) != "sample.summary.json" {
		t.Fatal(summary)
	}
	if err := s.Save(out, summary); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	const header = "goos: linux\ngoarch: arm64\npkg: github.com/fatedier/frp/test/bench\ncpu: model\n" +
		"frp-commit: abcdef\nfrp-branch: main\ngo-version: go1.26.7\nfrp-version: 0.73.0\nbench-mode: docker\ngomaxprocs: 4\n\n"
	const line = "BenchmarkE2E/tcp-throughput/mux_plain/streams1-4\t1\t1000000000 ns/op\t125.000000 MB/s\t0.500000 frpc-cpu-s\t0.250000 frps-cpu-s\n"
	if !bytes.HasPrefix(b, []byte(header+line)) || bytes.Count(b, []byte("BenchmarkE2E/")) != 4 {
		t.Fatalf("unexpected output:\n%s", b)
	}
	b, err = os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	var got Summary
	if err := json.Unmarshal(b, &got); err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("summary round trip: %+v, %v", got, err)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		s.Samples[0].Metrics["MB/s"] = v
		if _, err := s.Bench(); err == nil {
			t.Fatalf("formatted invalid value %v", v)
		}
	}
}

func TestConfigs(t *testing.T) {
	server, client, _ := configs(Transport{Mux: true, Pool: 16, Encrypt: true}, serverIP, [5]int{1, 2, 3, 4}, 5)
	for _, s := range []string{server, client} {
		for _, key := range []string{`metricsServer.addr = "127.0.0.1"`, "metricsServer.pprofEnable = true", "transport.tcpMux = true", `log.level = "error"`} {
			if !strings.Contains(s, key) {
				t.Errorf("missing %q in %s", key, s)
			}
		}
	}
	if !strings.Contains(server, "transport.maxPoolCount = 32") || !strings.Contains(server, `proxyBindAddr = "127.0.0.1"`) ||
		!strings.Contains(client, "transport.poolCount = 16") || !strings.Contains(client, "transport.useEncryption = true") {
		t.Fatalf("unexpected configs: %s\n%s", server, client)
	}
}

func TestCappedLog(t *testing.T) {
	var log cappedLog
	b := make([]byte, 10_000)
	for range 2 {
		if n, err := log.Write(b); err != nil || n != len(b) || log.buf.Len() != 8192 {
			t.Fatalf("capped write = %d, %v (size %d)", n, err, log.buf.Len())
		}
	}
}

// Package runner manages frp processes and records benchmark samples.
package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Environment struct {
	GOOS       string `json:"goos"`
	GOARCH     string `json:"goarch"`
	GoVersion  string `json:"go_version"`
	CPU        string `json:"cpu"`
	CPUSource  string `json:"cpu_source"`
	Commit     string `json:"frp_commit"`
	Branch     string `json:"frp_branch"`
	Version    string `json:"frp_version"`
	Mode       string `json:"bench_mode"`
	GOMAXPROCS int    `json:"gomaxprocs"`
}

type Sample struct {
	Scenario  string             `json:"scenario"`
	Case      string             `json:"case"`
	Iteration int                `json:"iteration"`
	Params    map[string]any     `json:"parameters"`
	Elapsed   time.Duration      `json:"elapsed_ns"`
	Metrics   map[string]float64 `json:"metrics"`
	Raw       map[string]any     `json:"raw"`
}

type Summary struct {
	Started     time.Time   `json:"started_at"`
	Environment Environment `json:"environment"`
	Count       int         `json:"count"`
	Units       string      `json:"units"`
	Samples     []Sample    `json:"samples"`
}

func (s Summary) Bench() ([]byte, error) {
	var b bytes.Buffer
	e := s.Environment
	fmt.Fprintf(&b, "goos: %s\ngoarch: %s\npkg: github.com/fatedier/frp/test/bench\ncpu: %s\n", e.GOOS, e.GOARCH, e.CPU)
	fmt.Fprintf(&b, "frp-commit: %s\nfrp-branch: %s\ngo-version: %s\nfrp-version: %s\nbench-mode: %s\ngomaxprocs: %d\n\n",
		e.Commit, e.Branch, e.GoVersion, e.Version, e.Mode, e.GOMAXPROCS)
	for _, sample := range s.Samples {
		fmt.Fprintf(&b, "BenchmarkE2E/%s/%s-%d\t1\t%d ns/op", sample.Scenario, sample.Case, e.GOMAXPROCS, sample.Elapsed)
		for _, unit := range slices.Sorted(maps.Keys(sample.Metrics)) {
			value := sample.Metrics[unit]
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, fmt.Errorf("%s/%s: invalid %s", sample.Scenario, sample.Case, unit)
			}
			fmt.Fprintf(&b, "\t%.6f %s", value, unit)
		}
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

func (s Summary) Save(out, summaryOut string) error {
	bench, err := s.Bench()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	for _, file := range []string{out, summaryOut} {
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			return err
		}
	}
	if err := writeResult(summaryOut, append(data, '\n')); err != nil {
		return err
	}
	if err := writeResult(out, bench); err != nil {
		return err
	}
	_, err = os.Stdout.Write(bench)
	return err
}

func writeResult(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return matchDirOwner(path)
}

func SummaryPath(out string) string {
	return strings.TrimSuffix(out, ".bench") + ".summary.json"
}

// Command bench runs the L2 suite against real frps and frpc binaries.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/fatedier/frp/test/bench/metrics"
	"github.com/fatedier/frp/test/bench/runner"
	"github.com/fatedier/frp/test/bench/scenarios"
)

type options struct {
	bins                    runner.Binaries
	names, out, summary     string
	env                     runner.Environment
	count                   int
	duration                time.Duration
	netns, explicitDuration bool
}

func parse(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("bench-e2e", flag.ContinueOnError)
	f.StringVar(&o.bins.FRPS, "frps", "./bin/frps", "frps executable with metricsServer support")
	f.StringVar(&o.bins.FRPC, "frpc", "./bin/frpc", "frpc executable with metricsServer support")
	f.StringVar(&o.names, "scenarios", "", "comma-separated scenarios (default: all supported by mode)")
	f.IntVar(&o.count, "count", 5, "repetitions per case")
	f.DurationVar(&o.duration, "duration", 1500*time.Millisecond, "measurement duration per case (rtt-ramp defaults to 5s and weak-net to 4s)")
	f.StringVar(&o.env.Mode, "mode", "local", "local, quick or docker")
	f.StringVar(&o.out, "out", "", "benchmark output path")
	f.StringVar(&o.summary, "summary-out", "", "JSON summary path (default: alongside benchmark output)")
	f.StringVar(&o.env.Commit, "commit", "", "frp git commit")
	f.StringVar(&o.env.Branch, "branch", "", "frp git branch")
	f.StringVar(&o.env.Version, "version", "", "frp version (default: query both binaries)")
	f.IntVar(&o.env.GOMAXPROCS, "gomaxprocs", runtime.GOMAXPROCS(0), "GOMAXPROCS for driver and both binaries")
	f.BoolVar(&o.netns, "netns", true, "allow isolated network namespaces for rtt-ramp and weak-net")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	f.Visit(func(f *flag.Flag) {
		if f.Name == "duration" {
			o.explicitDuration = true
		}
	})
	if f.NArg() != 0 {
		return o, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	if o.env.Mode != "local" && o.env.Mode != "quick" && o.env.Mode != "docker" {
		return o, fmt.Errorf("unknown mode %q", o.env.Mode)
	}
	if o.count <= 0 || o.env.GOMAXPROCS <= 0 || o.duration <= 0 || o.duration+20*time.Second < 0 {
		return o, errors.New("count, gomaxprocs and duration must be positive and within range")
	}
	return o, nil
}

func (o options) caseDuration(name string) time.Duration {
	if !o.explicitDuration {
		switch name {
		case "rtt-ramp":
			return 5 * time.Second
		case "weak-net":
			return 4 * time.Second
		}
	}
	return o.duration
}

func (o options) selectScenarios() ([]scenarios.Scenario, error) {
	docker := o.env.Mode == "docker" && runtime.GOOS == "linux"
	available := make(map[string]scenarios.Scenario)
	var selected []scenarios.Scenario
	for _, s := range scenarios.All {
		available[s.Name()] = s
		if o.names == "" && (!s.RequiresLinux() || o.env.Mode == "docker") {
			selected = append(selected, s)
		}
	}
	if o.names != "" {
		for name := range strings.SplitSeq(o.names, ",") {
			name = strings.TrimSpace(name)
			s, ok := available[name]
			if !ok {
				return nil, fmt.Errorf("unknown or duplicate scenario %q", name)
			}
			selected = append(selected, s)
			delete(available, name)
		}
	}
	for _, s := range selected {
		if s.RequiresLinux() && !docker {
			return nil, fmt.Errorf("%s requires Linux isolation, use hack/run-bench-e2e.sh --mode=docker", s.Name())
		}
		if s.RequiresNetem() && !o.netns {
			return nil, fmt.Errorf("%s requires --netns and tc netem", s.Name())
		}
	}
	return selected, nil
}

func query(ctx context.Context, cmd string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cmd, args...).Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", cmd, strings.Join(args, " "), err)
	}
	return strings.Join(strings.Fields(string(out)), " "), nil
}

func cpuName(ctx context.Context) string {
	if runtime.GOOS == "darwin" {
		if name, err := query(ctx, "sysctl", "-n", "machdep.cpu.brand_string"); err == nil {
			return name
		}
	}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			key, v, _ := strings.Cut(line, ":")
			switch strings.TrimSpace(key) {
			case "model name", "Hardware", "Processor", "CPU part":
				return strings.TrimSpace(v)
			}
		}
	}
	return runtime.GOARCH
}

func (o *options) metadata(ctx context.Context) error {
	e := &o.env
	e.GOOS, e.GOARCH, e.GoVersion = runtime.GOOS, runtime.GOARCH, runtime.Version()
	e.CPU, e.CPUSource = cpuName(ctx), metrics.CPUSource
	if e.Commit == "" {
		e.Commit, _ = query(ctx, "git", "rev-parse", "HEAD")
		if e.Commit == "" {
			e.Commit = "unknown"
		}
	}
	if e.Branch == "" {
		e.Branch, _ = query(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD")
		if e.Branch == "" {
			e.Branch = "unknown"
		}
	}
	if e.Version == "" {
		version, err := o.bins.Version(ctx)
		if err != nil {
			return err
		}
		e.Version = version
	}
	if o.out == "" {
		o.out = fmt.Sprintf(".cache/bench/%s-%.8s-l2-%s.bench", time.Now().Format("20060102-150405"), e.Commit, e.Mode)
	}
	if o.summary == "" {
		o.summary = runner.SummaryPath(o.out)
	}
	out, err := filepath.Abs(o.out)
	if err != nil {
		return err
	}
	summary, err := filepath.Abs(o.summary)
	if err != nil {
		return err
	}
	if out == summary {
		return errors.New("out and summary-out must be different files")
	}
	return nil
}

func run(ctx context.Context, args []string) error {
	// Internal helpers are executed with ip netns exec. They never start a suite.
	if len(args) == 2 {
		switch args[0] {
		case "health", "probe":
			return runner.Probe(ctx, args[0], args[1])
		case "source":
			return scenarios.ServeSource(ctx, args[1])
		}
	}
	if len(args) == 3 && (args[0] == "ramp" || args[0] == "weak") {
		d, err := time.ParseDuration(args[2])
		if err != nil {
			return err
		}
		if args[0] == "weak" {
			r, err := scenarios.RunWeakLoad(ctx, args[1], d)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(r)
		}
		return scenarios.RunRampLoad(ctx, args[1], d)
	}
	o, err := parse(args)
	if err != nil {
		return err
	}
	selected, err := o.selectScenarios()
	if err != nil {
		return err
	}
	runtime.GOMAXPROCS(o.env.GOMAXPROCS)
	if err := o.metadata(ctx); err != nil {
		return err
	}
	result := runner.Summary{
		Started: time.Now().UTC(), Environment: o.env, Count: o.count,
		Units: "MB/s = 1e6 verified bytes/s. Heap MiB = go_memstats_alloc_bytes / 1048576. CPU = process seconds. Error rate = fraction.",
	}
	for _, s := range selected {
		if s.Name() == "short-conn-cps" {
			fmt.Fprintln(os.Stderr, "pool0 requests poolCount=0. This checkout's frpc defaults 0 to 1. External binaries may differ.")
		}
		d := o.caseDuration(s.Name())
		for i := range o.count {
			fmt.Fprintf(os.Stderr, "%s [%d/%d] %s per case\n", s.Name(), i+1, o.count, d)
			samples, err := s.Run(ctx, o.bins, d)
			if err != nil {
				return fmt.Errorf("%s: %w", s.Name(), err)
			}
			for j := range samples {
				samples[j].Scenario, samples[j].Iteration = s.Name(), i+1
			}
			result.Samples = append(result.Samples, samples...)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return result.Save(o.out, o.summary)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "bench-e2e:", err)
		os.Exit(1)
	}
}

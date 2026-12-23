package main

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fatedier/frp/test/bench/scenarios"
)

func TestModes(t *testing.T) {
	for _, mode := range []string{"local", "quick"} {
		o, err := parse([]string{"--mode=" + mode})
		if err != nil {
			t.Fatal(err)
		}
		ss, err := o.selectScenarios()
		if err != nil || len(ss) != 2 || ss[0].Name() != "tcp-throughput" || ss[1].Name() != "slow-stream-mem" {
			t.Fatalf("bad defaults for %s: %v, %v", mode, ss, err)
		}
		for _, name := range []string{"rtt-ramp", "short-conn-cps", "weak-net", "http-qps", "udp-pps"} {
			o.names = name
			if _, err := o.selectScenarios(); err == nil || !strings.Contains(err.Error(), "--mode=docker") {
				t.Errorf("expected Docker guidance for %s, got %v", name, err)
			}
		}
	}
}

func TestInvalidOptions(t *testing.T) {
	for _, arg := range []string{"--mode=unsafe", "--count=0", "--duration=0", "--duration=-1s", "--gomaxprocs=-1", "--scenarios=udp", "extra"} {
		o, err := parse([]string{arg})
		if err == nil {
			_, err = o.selectScenarios()
		}
		if err == nil {
			t.Errorf("accepted %q", arg)
		}
	}
}

func TestDockerScenarios(t *testing.T) {
	o, err := parse([]string{"--mode=docker"})
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(scenarios.All))
	for _, s := range scenarios.All {
		names = append(names, s.Name())
		if s.RequiresNetem() != (s.Name() == "rtt-ramp" || s.Name() == "weak-net") {
			t.Errorf("wrong netem requirement for %s", s.Name())
		}
	}
	const want = "tcp-throughput,rtt-ramp,slow-stream-mem,short-conn-cps,weak-net,http-qps,udp-pps"
	if strings.Join(names, ",") != want {
		t.Fatalf("unexpected scenario list %v", names)
	}
	ss, err := o.selectScenarios()
	if runtime.GOOS != "linux" {
		if err == nil || !strings.Contains(err.Error(), "Linux isolation") {
			t.Errorf("missing Docker host guard: %v", err)
		}
		return
	}
	if err != nil || len(ss) != len(names) {
		t.Fatalf("unexpected Docker selection: %v, %v", ss, err)
	}
	o.netns = false
	for _, name := range []string{"rtt-ramp", "weak-net"} {
		o.names = name
		if _, err := o.selectScenarios(); err == nil || !strings.Contains(err.Error(), "--netns") {
			t.Errorf("expected netem guard for %s, got %v", name, err)
		}
	}
}

func TestCaseDuration(t *testing.T) {
	for _, d := range []time.Duration{0, 1500 * time.Millisecond, 750 * time.Millisecond} {
		args := []string{"--mode=docker"}
		if d > 0 {
			args = append(args, "--duration="+d.String())
		}
		o, err := parse(args)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scenarios.All {
			want := d
			if d == 0 {
				want = 1500 * time.Millisecond
				switch s.Name() {
				case "rtt-ramp":
					want = 5 * time.Second
				case "weak-net":
					want = 4 * time.Second
				}
			}
			if got := o.caseDuration(s.Name()); got != want {
				t.Errorf("%s with %v: got %s, want %s", s.Name(), args, got, want)
			}
		}
	}
}

package main

import (
	"strings"
	"testing"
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
		for _, name := range []string{"rtt-ramp", "short-conn-cps"} {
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

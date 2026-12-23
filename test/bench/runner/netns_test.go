package runner

import (
	"math"
	"strings"
	"testing"
	"time"
)

const vethOffloads = `tcp-segmentation-offload: off
	tx-tcp-segmentation: off
	tx-tcp-ecn-segmentation: off
	tx-tcp-mangleid-segmentation: off
	tx-tcp6-segmentation: off
	tx-tcp-accecn-segmentation: off
generic-segmentation-offload: off
generic-receive-offload: off
large-receive-offload: off [fixed]
tx-udp-segmentation: off
`

func TestOffloadsDisabled(t *testing.T) {
	for _, out := range []string{
		vethOffloads,
		strings.Replace(vethOffloads, "generic-receive-offload: off", "generic-receive-offload: off [fixed]", 1),
		strings.Replace(vethOffloads, "tx-udp-segmentation: off", "tx-udp-segmentation: off [fixed]", 1),
		strings.Replace(vethOffloads, "tx-udp-segmentation: off\n", "", 1),
	} {
		if err := hasOffloadsDisabled(out); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{
		"tcp-segmentation-offload",
		"generic-segmentation-offload",
		"generic-receive-offload",
		"tx-udp-segmentation",
	} {
		t.Run(name, func(t *testing.T) {
			enabled := strings.Replace(vethOffloads, name+": off", name+": on", 1)
			if hasOffloadsDisabled(enabled) == nil {
				t.Errorf("accepted enabled %s", name)
			}
			if name != "tx-udp-segmentation" {
				missing := strings.Replace(vethOffloads, name+": off\n", "", 1)
				if hasOffloadsDisabled(missing) == nil {
					t.Errorf("accepted missing %s", name)
				}
			}
		})
	}
}

func TestOffloadArgs(t *testing.T) {
	const required = "tcp-segmentation-offload: on\ngeneric-segmentation-offload: on\ngeneric-receive-offload: on\n"
	const flags = "tso off gso off gro off"
	for _, tc := range []struct{ out, want string }{
		{required + "tx-udp-segmentation: on", flags + " tx-udp-segmentation off"},
		{required, flags},
		{required + "tx-udp-segmentation: off [fixed]", flags},
		{strings.Replace(vethOffloads, "tx-udp-segmentation: off", "tx-udp-segmentation: on", 1), "tx-udp-segmentation off"},
		{vethOffloads, ""},
	} {
		args, err := offloadArgs(tc.out)
		if err != nil || strings.Join(args, " ") != tc.want {
			t.Errorf("ethtool arguments = %v, %v, want %q", args, err, tc.want)
		}
	}
}

func TestNetemSettings(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		cfg        Netem
		args, show string
	}{
		{
			Netem{100 * ms, 5 * ms, 0.5, "50mbit"},
			"delay 50ms 5ms loss 0.5% rate 50mbit",
			"qdisc netem 80d3: root refcnt 2 limit 1000 delay 50ms  5ms loss 0.5% rate 50Mbit seed 1712550954948428279",
		},
		{
			Netem{200 * ms, 10 * ms, 1.5, "20mbit"},
			"delay 100ms 10ms loss 1.5% rate 20mbit",
			"qdisc netem 80d3: root refcnt 2 limit 1000 delay 100ms  10ms loss 1.5% rate 20Mbit seed 1712550954948428279",
		},
		{
			Netem{RTT: 50 * ms, Rate: "20Mbit"},
			"delay 25ms rate 20mbit",
			"qdisc netem 80d3: root refcnt 2 limit 1000 delay 25ms rate 20Mbit seed 1712550954948428279",
		},
		{
			Netem{100 * ms, 5 * ms, 0.5, "500kbit"},
			"delay 50ms 5ms loss 0.5% rate 500kbit",
			"qdisc netem 80d3: root refcnt 2 limit 1000 delay 50ms  5ms loss 0.5% rate 500Kbit seed 1712550954948428279",
		},
		{Netem{RTT: 50 * ms}, "delay 25ms", "qdisc netem 8001: root delay 25000us"},
		{Netem{Loss: 0.5, Rate: "0.5Mbit"}, "delay 0ms loss 0.5% rate 0.5mbit", "qdisc netem 8001: root loss 0.50009% rate 500Kbit"},
	} {
		if err := tc.cfg.validate(); err != nil {
			t.Error(err)
		}
		if got := strings.Join(tc.cfg.args(), " "); got != tc.args {
			t.Errorf("got %q, want %q", got, tc.args)
		}
		if !hasNetem(tc.show, tc.cfg) {
			t.Errorf("rejected %q", tc.show)
		}
	}
}

func TestNetemMismatch(t *testing.T) {
	want := Netem{100 * time.Millisecond, 5 * time.Millisecond, 0.5, "50mbit"}
	const line = "qdisc netem 8001: root delay 50ms  5ms loss 0.5% rate 50Mbit"
	for _, change := range [][2]string{
		{"netem", "noqueue"},
		{"50ms", "25ms"},
		{"  5ms", ""},
		{"  5ms", "  6ms"},
		{"loss 0.5%", ""},
		{"0.5%", "0.50011%"},
		{"0.5%", "0.5"},
		{"0.5%", "NaN%"},
		{"rate 50Mbit", ""},
		{"50Mbit", "50Kbit"},
		{"50Mbit", "20Mbit"},
		{"50Mbit", ""},
	} {
		if out := strings.Replace(line, change[0], change[1], 1); hasNetem(out, want) {
			t.Errorf("accepted %q", out)
		}
	}
	for _, extra := range []string{" 5ms", " loss 0.5%", " rate 50Mbit"} {
		if hasNetem("qdisc netem 8001: root delay 50ms"+extra, Netem{RTT: want.RTT}) {
			t.Errorf("accepted unexpected %q", extra)
		}
	}
}

func TestNetemValidation(t *testing.T) {
	for _, n := range []Netem{
		{RTT: -1},
		{Jitter: -1},
		{Jitter: time.Millisecond},
		{Loss: -1},
		{Loss: 100},
		{Loss: math.NaN()},
		{Loss: math.Inf(1)},
		{Rate: "0mbit"},
		{Rate: "1mbps"},
		{Rate: "10"},
		{Rate: "-1bit"},
		{Rate: "5mbit delay 1ms"},
	} {
		if n.validate() == nil {
			t.Errorf("accepted %+v", n)
		}
	}
	for _, rate := range []string{"", "8bit", "500Kbit", "2.5Mbit", "1GBIT", "1tbit"} {
		if err := (Netem{Rate: rate}).validate(); err != nil {
			t.Error(err)
		}
	}
}

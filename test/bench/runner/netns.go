package runner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	nsServer = "ns-s"
	nsClient = "ns-c"
	serverIP = "10.201.0.1"
	clientIP = "10.201.0.2"
)

func helper(ctx context.Context, ns string, args ...string) ([]byte, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := command(ctx, ns, self, args...)
	var log cappedLog
	cmd.Stderr = &log
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w: %s", args[0], ns, err, log.buf.String())
	}
	return out, nil
}

func RampLoad(ctx context.Context, target string, duration time.Duration) ([]byte, error) {
	return helper(ctx, nsServer, "ramp", target, duration.String())
}

func WeakLoad(ctx context.Context, target string, duration time.Duration) ([]byte, error) {
	return helper(ctx, nsServer, "weak", target, duration.String())
}

func ip(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// Netem splits RTT equally across both devices. Jitter, loss percentage and
// rate apply independently to traffic leaving each device.
type Netem struct {
	RTT, Jitter time.Duration
	Loss        float64
	Rate        string
}

var ratePattern = regexp.MustCompile(`^([0-9]+(?:[.][0-9]+)?)([kmgt]?)bit$`)

// tc can print a different SI prefix or capitalization than it received.
func bitsPerSecond(rate string) (float64, bool) {
	m := ratePattern.FindStringSubmatch(strings.ToLower(rate))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if m[2] != "" {
		n *= math.Pow10(3 * (strings.Index("kmgt", m[2]) + 1))
	}
	return n, err == nil && n > 0 && !math.IsInf(n, 0)
}

func (n Netem) validate() error {
	if n.RTT < 0 || n.Jitter < 0 || (n.Jitter > 0 && n.RTT/2 == 0) {
		return errors.New("netem requires non-negative RTT and jitter, with positive delay for jitter")
	}
	if math.IsNaN(n.Loss) || n.Loss < 0 || n.Loss >= 100 {
		return errors.New("netem loss must be in [0, 100)")
	}
	if n.Rate != "" {
		if _, ok := bitsPerSecond(n.Rate); !ok {
			return fmt.Errorf("invalid netem rate %q", n.Rate)
		}
	}
	return nil
}

func (n Netem) args() []string {
	ms := func(d time.Duration) string {
		return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', -1, 64) + "ms"
	}
	args := []string{"delay", ms(n.RTT / 2)}
	if n.Jitter > 0 {
		args = append(args, ms(n.Jitter))
	}
	if n.Loss > 0 {
		args = append(args, "loss", strconv.FormatFloat(n.Loss, 'f', -1, 64)+"%")
	}
	if n.Rate != "" {
		args = append(args, "rate", strings.ToLower(n.Rate))
	}
	return args
}

func hasNetem(out string, want Netem) bool {
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "qdisc" || fields[1] != "netem" {
			continue
		}
		// tc omits zero settings and prints jitter immediately after delay.
		var delay, jitter time.Duration
		var loss float64
		var hasLoss bool
		var rate string
		for i, field := range fields {
			if field != "delay" && field != "loss" && field != "rate" {
				continue
			}
			if i+1 == len(fields) {
				return false
			}
			value := fields[i+1]
			switch field {
			case "delay":
				var err error
				delay, err = time.ParseDuration(value)
				if err != nil {
					return false
				}
				if i+2 < len(fields) {
					jitter, _ = time.ParseDuration(fields[i+2])
				}
			case "loss":
				hasLoss = true
				pct, ok := strings.CutSuffix(value, "%")
				var err error
				loss, err = strconv.ParseFloat(pct, 64)
				if !ok || err != nil {
					return false
				}
			case "rate":
				rate = value
			}
		}
		if rate != "" || want.Rate != "" {
			got, ok := bitsPerSecond(rate)
			expected, valid := bitsPerSecond(want.Rate)
			if !ok || !valid || got != expected {
				return false
			}
		}
		return delay == want.RTT/2 && jitter == want.Jitter &&
			hasLoss == (want.Loss > 0) && math.Abs(loss-want.Loss) <= 1e-4
	}
	return false
}

// Only request changes for enabled features. Older kernels may omit UDP
// segmentation, and some features are permanently disabled.
func offloadArgs(out string) ([]string, error) {
	states := make(map[string]string)
	for line := range strings.SplitSeq(out, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if ok {
			states[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	var args []string
	for _, feature := range []struct{ name, flag string }{
		{"tcp-segmentation-offload", "tso"},
		{"generic-segmentation-offload", "gso"},
		{"generic-receive-offload", "gro"},
		{"tx-udp-segmentation", "tx-udp-segmentation"},
	} {
		state, ok := states[feature.name]
		if !ok {
			if feature.name == "tx-udp-segmentation" {
				continue
			}
			return nil, fmt.Errorf("ethtool did not report %s", feature.name)
		}
		switch state {
		case "off", "off [fixed]":
			continue
		case "on":
			args = append(args, feature.flag, "off")
		default:
			return nil, fmt.Errorf("unexpected %s state %q", feature.name, state)
		}
	}
	return args, nil
}

func hasOffloadsDisabled(out string) error {
	args, err := offloadArgs(out)
	if err != nil {
		return err
	}
	if len(args) != 0 {
		return fmt.Errorf("ethtool still reports %s enabled", args[0])
	}
	return nil
}

func disableOffloads(ctx context.Context, ns, dev string) error {
	show := []string{"netns", "exec", ns, "ethtool", "-k", dev}
	out, err := ip(ctx, show...)
	if err != nil {
		return err
	}
	args, err := offloadArgs(out)
	if err != nil || len(args) == 0 {
		return err
	}
	set := []string{"netns", "exec", ns, "ethtool", "-K", dev}
	if _, err := ip(ctx, append(set, args...)...); err != nil {
		return err
	}
	out, err = ip(ctx, show...)
	if err != nil {
		return err
	}
	return hasOffloadsDisabled(out)
}

func WithNetem(ctx context.Context, rtt time.Duration, run func() error) error {
	return WithNetemConfig(ctx, Netem{RTT: rtt}, run)
}

// WithNetemConfig owns only the namespaces it creates. Both veth ends live inside
// the pair, so deleting the namespaces also removes the devices and qdiscs.
func WithNetemConfig(ctx context.Context, n Netem, run func() error) (err error) {
	if err := n.validate(); err != nil {
		return err
	}
	for _, ns := range []string{nsServer, nsClient} {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Complete each add/delete even if the parent receives a signal.
		if _, err := ip(context.WithoutCancel(ctx), "netns", "add", ns); err != nil {
			return err
		}
		defer func() {
			_, delErr := ip(context.WithoutCancel(ctx), "netns", "del", ns)
			err = errors.Join(err, delErr)
		}()
	}
	if _, err := ip(ctx, "-n", nsServer, "link", "add", "veth-s", "type", "veth", "peer", "name", "veth-c", "netns", nsClient); err != nil {
		return err
	}
	ends := []struct{ ns, dev, addr string }{{nsServer, "veth-s", serverIP}, {nsClient, "veth-c", clientIP}}
	for _, end := range ends {
		for _, args := range [][]string{
			{"-n", end.ns, "link", "set", "lo", "up"},
			{"-n", end.ns, "addr", "add", end.addr + "/24", "dev", end.dev},
			{"-n", end.ns, "link", "set", end.dev, "mtu", "1500", "up"},
		} {
			if _, err := ip(ctx, args...); err != nil {
				return err
			}
		}
	}
	// Netem drops an entire batch if segmentation happens after the qdisc.
	if n.Loss > 0 {
		for _, end := range ends {
			if err := disableOffloads(ctx, end.ns, end.dev); err != nil {
				return fmt.Errorf("%s: %w", end.dev, err)
			}
		}
	}
	settings := n.args()
	for _, end := range ends {
		add := []string{"netns", "exec", end.ns, "tc", "qdisc", "add", "dev", end.dev, "root", "netem"}
		if _, err := ip(ctx, append(add, settings...)...); err != nil {
			return err
		}
		out, err := ip(ctx, "netns", "exec", end.ns, "tc", "qdisc", "show", "dev", end.dev)
		if err != nil {
			return err
		}
		if !hasNetem(out, n) {
			return fmt.Errorf("%s: expected netem %s, got %q", end.dev, strings.Join(settings, " "), out)
		}
	}
	return run()
}

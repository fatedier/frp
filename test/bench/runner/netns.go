package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

func ip(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

func hasDelay(out string, want time.Duration) bool {
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "qdisc" || fields[1] != "netem" {
			continue
		}
		for i, field := range fields {
			if field == "delay" && i+1 < len(fields) {
				got, err := time.ParseDuration(fields[i+1])
				return err == nil && got == want
			}
		}
	}
	return false
}

// WithNetem owns only the namespaces it creates. Both veth ends live inside
// the pair, so deleting the namespaces also removes the devices and qdiscs.
func WithNetem(ctx context.Context, rtt time.Duration, run func() error) (err error) {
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
	delay := (rtt / 2).String()
	for _, end := range []struct{ ns, dev, addr string }{{nsServer, "veth-s", serverIP}, {nsClient, "veth-c", clientIP}} {
		for _, args := range [][]string{
			{"-n", end.ns, "link", "set", "lo", "up"},
			{"-n", end.ns, "addr", "add", end.addr + "/24", "dev", end.dev},
			{"-n", end.ns, "link", "set", end.dev, "mtu", "1500", "up"},
			{"netns", "exec", end.ns, "tc", "qdisc", "add", "dev", end.dev, "root", "netem", "delay", delay},
		} {
			if _, err := ip(ctx, args...); err != nil {
				return err
			}
		}
		out, err := ip(ctx, "netns", "exec", end.ns, "tc", "qdisc", "show", "dev", end.dev)
		if err != nil {
			return err
		}
		if !hasDelay(out, rtt/2) {
			return fmt.Errorf("%s: expected netem delay %s, got %q", end.dev, delay, out)
		}
	}
	return run()
}

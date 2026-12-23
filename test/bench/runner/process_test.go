package runner

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStartupFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh and false utilities")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b := Binaries{FRPS: "false", FRPC: "false"}
	err := b.WithPair(ctx, Transport{Mux: true}, 17001, func(context.Context, *Pair) error {
		t.Fatal("load started without a healthy server")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "metricsServer") || !strings.Contains(err.Error(), "exited unexpectedly") {
		t.Fatalf("missing startup diagnostics: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("temporary files after failure: %v, %v", files, err)
	}
}

func TestSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh and false utilities")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s := &session{}
	s.ctx, s.cancel = context.WithCancelCause(ctx)
	if _, err := s.start("", "sh", "-c", "echo output; echo diagnostic >&2; exit 7"); err != nil {
		t.Fatal(err)
	}
	<-s.ctx.Done()
	err := s.finish(nil)
	if err == nil || !strings.Contains(err.Error(), "output") || !strings.Contains(err.Error(), "diagnostic") {
		t.Fatalf("lost child output: %v", err)
	}
}

func TestNetemDelay(t *testing.T) {
	const want = 25 * time.Millisecond
	for _, delay := range []string{"25ms", "25.0ms", "25000us"} {
		if !hasDelay("qdisc netem 8001: root refcnt 2 limit 1000 delay "+delay+"\n", want) {
			t.Errorf("rejected %q", delay)
		}
	}
	for _, output := range []string{"qdisc noqueue 0: root", "qdisc netem 8001: root delay 50ms", "qdisc netem 8001: root delay"} {
		if hasDelay(output, want) {
			t.Errorf("accepted %q", output)
		}
	}
}

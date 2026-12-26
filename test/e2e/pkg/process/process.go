package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	stopGracePeriod = time.Second
	stopWaitDelay   = 2 * time.Second
)

// SafeBuffer is a thread-safe wrapper around bytes.Buffer.
// It is safe to call Write and String concurrently.
type SafeBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	notifyCh chan struct{}
}

func (b *SafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if n > 0 && b.notifyCh != nil {
		close(b.notifyCh)
		b.notifyCh = nil
	}
	return n, err
}

func (b *SafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *SafeBuffer) snapshotAndWatch() (string, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshotAndWatchLocked()
}

func (b *SafeBuffer) snapshotAndWatchLocked() (string, <-chan struct{}) {
	if b.notifyCh == nil {
		b.notifyCh = make(chan struct{})
	}
	return b.buf.String(), b.notifyCh
}

type Process struct {
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	errorOutput *SafeBuffer
	stdOutput   *SafeBuffer

	done     chan struct{}
	closeOne sync.Once

	mu       sync.Mutex
	started  bool
	stopping bool
	stopDone chan struct{}
	stopped  bool
	exited   bool
	pgid     int
	waitErr  error
}

func NewWithEnvs(path string, params []string, envs []string) *Process {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, path, params...)
	cmd.Env = envs
	cmd.WaitDelay = stopWaitDelay
	configureProcessGroup(cmd)
	p := &Process{
		cmd:    cmd,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	p.errorOutput = &SafeBuffer{}
	p.stdOutput = &SafeBuffer{}
	cmd.Stderr = p.errorOutput
	cmd.Stdout = p.stdOutput
	return p
}

func (p *Process) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.started {
		return errors.New("process already started")
	}
	p.started = true

	if err := p.cmd.Start(); err != nil {
		p.waitErr = err
		p.exited = true
		p.closeDone()
		return err
	}
	p.pgid = processGroupID(p.cmd)
	go func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.exited = true
		p.mu.Unlock()
		p.closeDone()
	}()
	return nil
}

func (p *Process) closeDone() {
	p.closeOne.Do(func() {
		close(p.done)
		// Release the context only after completion so it never kills the leader.
		if p.cancel != nil {
			p.cancel()
		}
	})
}

// Done returns a channel that is closed when the process exits.
func (p *Process) Done() <-chan struct{} {
	return p.done
}

// Exited reports whether the process failed to start or Wait has returned.
func (p *Process) Exited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

// ExitErr returns the start or wait error, or nil while running or after success.
func (p *Process) ExitErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (p *Process) Stop() error {
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		return nil
	}
	// Wait can finish while Stop is still cleaning up the process group.
	if p.stopping {
		stopDone := p.stopDone
		p.mu.Unlock()
		<-stopDone
		return p.ExitErr()
	}
	if p.stopped || p.exited {
		err := p.waitErr
		p.mu.Unlock()
		return err
	}
	stopDone := make(chan struct{})
	p.stopping = true
	p.stopDone = stopDone
	cmd, pgid := p.cmd, p.pgid
	p.mu.Unlock()

	// Signals are best effort. All callers get the same result from Wait.
	signaled, _ := terminateProcess(cmd, pgid)
	if signaled {
		deadline := time.Now().Add(stopGracePeriod)
		timer := time.NewTimer(stopGracePeriod)
		groupDone := true
		select {
		case <-p.done:
			timer.Stop()
			groupDone = waitForProcessGroupExit(pgid, time.Until(deadline))
		case <-timer.C:
			groupDone = p.Exited() && !processGroupAlive(pgid)
		}
		if !groupDone {
			killDeadline := time.Now().Add(stopWaitDelay)
			_ = killProcess(cmd, pgid)
			<-p.done
			_ = waitForProcessGroupExit(pgid, time.Until(killDeadline))
		}
	}
	<-p.done

	p.mu.Lock()
	p.stopping = false
	p.stopped = true
	err := p.waitErr
	close(stopDone)
	p.mu.Unlock()
	return err
}

func (p *Process) ErrorOutput() string {
	return p.errorOutput.String()
}

func (p *Process) StdOutput() string {
	return p.stdOutput.String()
}

func (p *Process) Output() string {
	return p.stdOutput.String() + p.errorOutput.String()
}

// Take both snapshots and subscribe under the same locks so a write between
// matching and selecting always wakes the waiter. Matchers run unlocked.
func (p *Process) snapshotAndWatch() (string, <-chan struct{}, <-chan struct{}) {
	p.stdOutput.mu.Lock()
	defer p.stdOutput.mu.Unlock()
	p.errorOutput.mu.Lock()
	defer p.errorOutput.mu.Unlock()

	stdout, stdoutCh := p.stdOutput.snapshotAndWatchLocked()
	stderr, stderrCh := p.errorOutput.snapshotAndWatchLocked()
	return stdout + stderr, stdoutCh, stderrCh
}

// CountOutput returns how many times pattern appears in the current accumulated output.
func (p *Process) CountOutput(pattern string) int {
	return strings.Count(p.Output(), pattern)
}

// WaitForOutput waits until the combined process output contains the pattern
// count time(s) or the timeout is reached. It also returns early if the process exits.
func (p *Process) WaitForOutput(pattern string, count int, timeout time.Duration) error {
	return p.WaitForOutputMatch(fmt.Sprintf("%d occurrence(s) of %q", count, pattern), timeout, func(output string) bool {
		return strings.Count(output, pattern) >= count
	})
}

// WaitForOutputMatch checks the combined output on writes and once more on exit or timeout.
func (p *Process) WaitForOutputMatch(description string, timeout time.Duration, matches func(string) bool) error {
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	finalCheck := func(reason error) error {
		if matches(p.Output()) {
			return nil
		}
		return reason
	}

	for {
		output, stdoutCh, stderrCh := p.snapshotAndWatch()
		if matches(output) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return finalCheck(fmt.Errorf("timeout waiting for %s", description))
		}
		select {
		case <-stdoutCh:
		case <-stderrCh:
		case <-p.Done():
			return finalCheck(fmt.Errorf("process exited before %s found", description))
		case <-timer.C:
			return finalCheck(fmt.Errorf("timeout waiting for %s", description))
		}
	}
}

//go:build unix

package process

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const processTimeout = 5 * time.Second

func startShell(t *testing.T, script string, files ...*os.File) *Process {
	t.Helper()
	p := NewWithEnvs("/bin/sh", []string{"-c", script}, nil)
	p.cmd.ExtraFiles = files
	require.NoError(t, p.Start())
	t.Cleanup(func() { _ = p.Stop() })
	return p
}

func waitForDone(t *testing.T, p *Process) {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(processTimeout):
		t.Fatal("timed out waiting for process completion")
	}
}

func requireExitSignal(t *testing.T, err error, sig syscall.Signal) {
	t.Helper()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, sig, exitErr.Sys().(syscall.WaitStatus).Signal())
}

func TestIndependentProcessGroups(t *testing.T) {
	first := startShell(t, "exec sleep 10")
	second := startShell(t, "exec sleep 10")
	for _, p := range []*Process{first, second} {
		pid := p.cmd.Process.Pid
		pgid, err := unix.Getpgid(pid)
		require.NoError(t, err)
		require.Equal(t, pid, pgid)
		require.False(t, p.Exited())
		require.NoError(t, p.ExitErr())
	}
	require.NotEqual(t, first.cmd.Process.Pid, second.cmd.Process.Pid)
	requireExitSignal(t, first.Stop(), syscall.SIGTERM)
	waitForDone(t, first)
	require.True(t, first.Exited())
	require.NoError(t, second.cmd.Process.Signal(syscall.Signal(0)))
	require.False(t, second.Exited())
	requireExitSignal(t, second.Stop(), syscall.SIGTERM)
}

func TestNaturalExit(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			p := startShell(t, "printf out; printf err >&2; exit "+strconv.Itoa(code))
			waitForDone(t, p)
			require.Equal(t, "outerr", p.Output())
			require.True(t, p.Exited())
			err := p.ExitErr()
			if code == 0 {
				require.NoError(t, err)
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, code, exitErr.ExitCode())
			}
			require.Equal(t, err, p.Stop())
			require.Equal(t, err, p.Stop())
		})
	}
}

func TestConcurrentStartAndStop(t *testing.T) {
	p := NewWithEnvs("/bin/sh", []string{"-c", "exit 0"}, nil)
	start := make(chan struct{})
	results := make(chan error, 2)
	for range cap(results) {
		go func() {
			<-start
			results <- p.Start()
		}()
	}
	close(start)
	stopErr := p.Stop()
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.EqualError(t, second, "process already started")
	waitForDone(t, p)
	if stopErr != nil {
		require.Same(t, stopErr, p.ExitErr())
	}
	require.Equal(t, p.ExitErr(), p.Stop())
}

func TestConcurrentStop(t *testing.T) {
	p := startShell(t, "exec sleep 10")
	start := make(chan struct{})
	results := make(chan error, 16)
	var ready sync.WaitGroup
	ready.Add(cap(results))
	for range cap(results) {
		go func() {
			ready.Done()
			<-start
			results <- p.Stop()
		}()
	}
	ready.Wait()
	close(start)
	waitForDone(t, p)
	err := p.ExitErr()
	requireExitSignal(t, err, syscall.SIGTERM)
	for range cap(results) {
		require.Same(t, err, <-results)
	}
	require.Same(t, err, p.Stop())
}

func TestStopDuringNaturalExit(t *testing.T) {
	for range 8 {
		p := startShell(t, "echo ready; exit 0")
		require.NoError(t, p.WaitForOutput("ready", 1, processTimeout))
		err := p.Stop()
		waitForDone(t, p)
		if err != nil {
			requireExitSignal(t, err, syscall.SIGTERM)
		}
		require.True(t, p.Exited())
		require.Equal(t, err, p.ExitErr())
		require.Equal(t, err, p.Stop())
	}
}

func TestStopGraceful(t *testing.T) {
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer writer.Close()
	p := startShell(t, `
		trap 'echo tail >&2; exit 0' TERM
		echo ready
		read line <&3
	`, reader)
	require.NoError(t, reader.Close())
	require.NoError(t, p.WaitForOutput("ready", 1, processTimeout))
	require.NoError(t, p.Stop())
	require.Contains(t, p.ErrorOutput(), "tail")
	waitForDone(t, p)
	require.True(t, p.Exited())
	require.NoError(t, p.ExitErr())
}

func TestStopEscalatesForGroup(t *testing.T) {
	// An independent pipe reaches EOF only when the child closes its end,
	// even if WaitDelay closes the captured output or the child is a zombie.
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	p := startShell(t, `
		trap '' TERM
		(printf x >&3; exec sleep 10 >&3) &
		echo $!
		wait
	`, writer)
	require.NoError(t, writer.Close())
	require.NoError(t, p.WaitForOutput("\n", 1, processTimeout))
	child, err := strconv.Atoi(strings.TrimSpace(p.StdOutput()))
	require.NoError(t, err)
	pgid, err := unix.Getpgid(child)
	require.NoError(t, err)
	require.Equal(t, p.cmd.Process.Pid, pgid)
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(processTimeout)))
	var b [1]byte
	_, err = io.ReadFull(reader, b[:])
	require.NoError(t, err)

	start := time.Now()
	requireExitSignal(t, p.Stop(), syscall.SIGKILL)
	require.GreaterOrEqual(t, time.Since(start), stopGracePeriod)
	waitForDone(t, p)
	_, err = reader.Read(b[:])
	require.ErrorIs(t, err, io.EOF)
}

func TestStopEscalatesAfterLeaderExitsOnSIGTERM(t *testing.T) {
	probe, writer, err := os.Pipe()
	require.NoError(t, err)
	defer probe.Close()
	// Closing release unblocks the child on fd 4 if escalation fails.
	blocker, release, err := os.Pipe()
	require.NoError(t, err)
	defer blocker.Close()
	defer release.Close()
	p := startShell(t, `
		trap 'echo leader-exiting >&2; exit 0' TERM
		(
			trap '' TERM
			printf x >&3
			read line <&4
		) &
		echo $!
		wait
	`, writer, blocker)
	require.NoError(t, writer.Close())
	require.NoError(t, probe.SetReadDeadline(time.Now().Add(processTimeout)))
	var b [1]byte
	_, err = io.ReadFull(probe, b[:])
	require.NoError(t, err)
	require.NoError(t, p.WaitForOutput("\n", 1, processTimeout))
	child, err := strconv.Atoi(strings.TrimSpace(p.StdOutput()))
	require.NoError(t, err)
	pgid, err := unix.Getpgid(child)
	require.NoError(t, err)
	require.Equal(t, p.cmd.Process.Pid, pgid)

	result := make(chan error, 1)
	start := time.Now()
	go func() { result <- p.Stop() }()
	require.Eventually(t, func() bool {
		return errors.Is(p.cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone)
	}, stopGracePeriod, 5*time.Millisecond)
	require.Less(t, time.Since(start), stopGracePeriod)
	require.False(t, p.Exited(), "Wait should still be draining the child's output pipes")

	select {
	case err = <-result:
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.GreaterOrEqual(t, elapsed, stopGracePeriod)
	case <-time.After(processTimeout):
		t.Fatal("timed out waiting for Stop")
	}
	require.Contains(t, p.ErrorOutput(), "leader-exiting")
	// Without a reaper, zombies can keep the PGID for the full
	// stopGracePeriod + stopWaitDelay, but their file descriptors are closed.
	_, err = probe.Read(b[:])
	require.ErrorIs(t, err, io.EOF)
}

func startShellWithDetachedStdioChild(t *testing.T) (*Process, *os.File) {
	t.Helper()
	probe, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = probe.Close() })
	// Release the child on fd 4 if Stop returns without killing it.
	blocker, release, err := os.Pipe()
	require.NoError(t, err)
	defer blocker.Close()
	t.Cleanup(func() { _ = release.Close() })
	p := startShell(t, `
		trap 'echo leader-exiting >&2; exit 0' TERM
		(
			trap '' TERM
			exec >/dev/null 2>&1
			printf x >&3
			read line <&4
		) &
		echo $!
		wait
	`, writer, blocker)
	require.NoError(t, writer.Close())
	require.NoError(t, probe.SetReadDeadline(time.Now().Add(processTimeout)))
	var b [1]byte
	_, err = io.ReadFull(probe, b[:])
	require.NoError(t, err)
	require.NoError(t, p.WaitForOutput("\n", 1, processTimeout))
	child, err := strconv.Atoi(strings.TrimSpace(p.StdOutput()))
	require.NoError(t, err)
	pgid, err := unix.Getpgid(child)
	require.NoError(t, err)
	require.Equal(t, p.cmd.Process.Pid, pgid)
	return p, probe
}

func TestStopEscalatesForDetachedStdioChild(t *testing.T) {
	p, probe := startShellWithDetachedStdioChild(t)
	result := make(chan error, 1)
	start := time.Now()
	go func() { result <- p.Stop() }()
	waitForDone(t, p)
	require.Less(t, time.Since(start), stopGracePeriod)
	require.NoError(t, p.ExitErr())
	require.Contains(t, p.ErrorOutput(), "leader-exiting")

	select {
	case err := <-result:
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.GreaterOrEqual(t, elapsed, stopGracePeriod)
	case <-time.After(processTimeout):
		t.Fatal("timed out waiting for Stop")
	}
	// An unreaped zombie can retain the PGID even after fd 3 reaches EOF.
	var b [1]byte
	_, err := probe.Read(b[:])
	require.ErrorIs(t, err, io.EOF)
}

func TestConcurrentStopWaitsForDetachedStdioChild(t *testing.T) {
	p, probe := startShellWithDetachedStdioChild(t)
	first := make(chan error, 1)
	start := time.Now()
	go func() { first <- p.Stop() }()
	waitForDone(t, p)
	require.True(t, p.Exited())
	require.Less(t, time.Since(start), stopGracePeriod)

	secondErr := p.Stop()
	require.GreaterOrEqual(t, time.Since(start), stopGracePeriod)
	require.NoError(t, secondErr)
	p.mu.Lock()
	stopped := p.stopped
	p.mu.Unlock()
	require.True(t, stopped, "second Stop returned while group cleanup was active")
	var b [1]byte
	_, err := probe.Read(b[:])
	require.ErrorIs(t, err, io.EOF)

	firstErr := <-first
	require.NoError(t, firstErr)
	require.Equal(t, firstErr, secondErr)
}

func TestStopWhileDrainingInheritedPipes(t *testing.T) {
	// The child holds both output pipes until we release it by closing writer.
	// Signaling the group after the leader is reaped would end the read early.
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer writer.Close()
	p := startShell(t, "read line <&3 & exit 0", reader)
	require.NoError(t, reader.Close())
	require.Eventually(t, func() bool {
		return errors.Is(p.cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone)
	}, processTimeout, 5*time.Millisecond)
	require.False(t, p.Exited())

	result := make(chan error, 1)
	go func() { result <- p.Stop() }()
	waitForDone(t, p)
	require.ErrorIs(t, <-result, exec.ErrWaitDelay)
	require.ErrorIs(t, p.ExitErr(), exec.ErrWaitDelay)
	require.ErrorIs(t, p.Stop(), exec.ErrWaitDelay)
}

package process

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWaitForOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &Process{stdOutput: &SafeBuffer{}, errorOutput: &SafeBuffer{}, done: make(chan struct{})}
		p.stdOutput.Write([]byte("ready\n"))
		require.NoError(t, p.WaitForOutput("ready", 1, time.Second))
		require.ErrorContains(t, p.WaitForOutput("ready", 2, time.Second), "timeout")

		go func() {
			time.Sleep(time.Millisecond)
			p.errorOutput.Write([]byte("ready\n"))
			p.closeDone()
		}()
		require.NoError(t, p.WaitForOutput("ready", 2, time.Second))
		require.ErrorContains(t, p.WaitForOutput("ready", 3, time.Second), "process exited")
	})
}

func TestWaitForOutputDuringLastPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &Process{stdOutput: &SafeBuffer{}, errorOutput: &SafeBuffer{}, done: make(chan struct{})}
		go func() {
			// The output arrives before the deadline but the next poll wakes after it.
			time.Sleep(5 * time.Millisecond)
			p.stdOutput.Write([]byte("ready"))
		}()
		require.NoError(t, p.WaitForOutput("ready", 1, 10*time.Millisecond))
	})
}

func newOutputProcess() *Process {
	return &Process{stdOutput: &SafeBuffer{}, errorOutput: &SafeBuffer{}, done: make(chan struct{})}
}

func TestSafeBufferSnapshotAndWatch(t *testing.T) {
	var b SafeBuffer
	b.Write([]byte("first"))
	require.Nil(t, b.notifyCh)
	output, ch := b.snapshotAndWatch()
	require.Equal(t, "first", output)
	b.Write(nil)
	_, same := b.snapshotAndWatch()
	require.Equal(t, ch, same)

	b.Write([]byte("second"))
	select {
	case <-ch:
	default:
		t.Fatal("write did not wake the watcher")
	}
	require.Nil(t, b.notifyCh)
	output, next := b.snapshotAndWatch()
	require.Equal(t, "firstsecond", output)
	require.NotEqual(t, ch, next)
}

func TestWaitForOutputWakesOnWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		for i, stream := range []*SafeBuffer{p.stdOutput, p.errorOutput} {
			start := time.Now()
			go func() {
				time.Sleep(5 * time.Millisecond)
				stream.Write([]byte("ready"))
			}()
			require.NoError(t, p.WaitForOutput("ready", i+1, time.Second))
			require.Equal(t, 5*time.Millisecond, time.Since(start))
		}
	})
}

func TestWaitForOutputBroadcast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		results := make(chan error, 8)
		start := time.Now()
		for range cap(results) {
			go func() {
				results <- p.WaitForOutput("ready", 1, time.Second)
			}()
		}
		synctest.Wait()
		p.stdOutput.Write([]byte("ready"))
		for range cap(results) {
			require.NoError(t, <-results)
		}
		require.Zero(t, time.Since(start))
	})
}

func TestWaitForOutputNoLostWakeup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		snapshot := make(chan struct{})
		written := make(chan struct{})
		go func() {
			<-snapshot
			p.stdOutput.Write([]byte("ready"))
			close(written)
		}()

		start := time.Now()
		err := p.WaitForOutputMatch("ready", time.Second, func(output string) bool {
			if output == "" {
				close(snapshot)
				<-written
			}
			// The matcher can read the latest output without holding either lock.
			require.Equal(t, "ready", p.Output())
			return output == "ready"
		})
		require.NoError(t, err)
		require.Zero(t, time.Since(start))
	})
}

func TestWaitForOutputFragments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		p.errorOutput.Write([]byte("dy"))
		go func() {
			time.Sleep(time.Millisecond)
			p.stdOutput.Write([]byte("re"))
			time.Sleep(time.Millisecond)
			p.stdOutput.Write([]byte("a"))
		}()
		start := time.Now()
		require.NoError(t, p.WaitForOutput("ready", 1, time.Second))
		require.Equal(t, 2*time.Millisecond, time.Since(start))
		require.Equal(t, "ready", p.Output())
	})
}

func TestWaitForOutputOnExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		go func() {
			time.Sleep(time.Millisecond)
			p.errorOutput.Write([]byte("tail"))
			p.closeDone()
		}()
		require.NoError(t, p.WaitForOutput("tail", 1, time.Second))
		<-p.Done()
		require.NoError(t, p.WaitForOutput("tail", 1, time.Second))
		require.EqualError(t, p.WaitForOutput("tail", 2, time.Second), `process exited before 2 occurrence(s) of "tail" found`)
		for _, timeout := range []time.Duration{0, -time.Second} {
			require.NoError(t, p.WaitForOutput("tail", 1, timeout))
			require.EqualError(t, p.WaitForOutput("tail", 2, timeout), `timeout waiting for 2 occurrence(s) of "tail"`)
		}
	})
}

func TestWaitForOutputDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() {
			for range 20 {
				time.Sleep(time.Millisecond)
				p.stdOutput.Write([]byte("noise"))
			}
		})
		start := time.Now()
		err := p.WaitForOutput("ready", 1, 10*time.Millisecond)
		require.EqualError(t, err, `timeout waiting for 1 occurrence(s) of "ready"`)
		require.Equal(t, 10*time.Millisecond, time.Since(start))
	})
}

func TestWaitForOutputFinalCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOutputProcess()
		err := p.WaitForOutputMatch("tail", time.Second, func(output string) bool {
			if output == "" {
				// The first match spans the deadline and misses the write.
				p.errorOutput.Write([]byte("tail"))
				time.Sleep(time.Second)
			}
			return output == "tail"
		})
		require.NoError(t, err)
	})
}

func TestConcurrentOutput(t *testing.T) {
	p := newOutputProcess()
	var wg sync.WaitGroup
	for _, stream := range []*SafeBuffer{p.stdOutput, p.errorOutput} {
		wg.Go(func() {
			for range 100 {
				stream.Write([]byte("abc"))
			}
		})
		wg.Go(func() {
			for range 100 {
				p.StdOutput()
				p.ErrorOutput()
				p.CountOutput("abc")
			}
		})
	}
	require.NoError(t, p.WaitForOutput("abc", 200, 5*time.Second))
	wg.Wait()
	require.Equal(t, 200, p.CountOutput("abc"))
}

func TestProcessStart(t *testing.T) {
	path, err := os.Executable()
	require.NoError(t, err)
	p := NewWithEnvs(path, []string{"-test.run=^$"}, nil)
	require.False(t, p.Exited())
	require.NoError(t, p.ExitErr())
	require.NoError(t, p.Stop())
	require.NoError(t, p.Start())
	require.EqualError(t, p.Start(), "process already started")
	err = p.Stop()
	require.True(t, p.Exited())
	require.Equal(t, err, p.ExitErr())
	require.Equal(t, err, p.Stop())
}

func TestProcessStartFailure(t *testing.T) {
	p := NewWithEnvs(filepath.Join("missing", "executable"), nil, nil)
	err := p.Start()
	require.ErrorIs(t, err, os.ErrNotExist)
	select {
	case <-p.Done():
	default:
		t.Fatal("Done is open after failed Start")
	}
	require.True(t, p.Exited())
	require.Same(t, err, p.ExitErr())
	require.Same(t, err, p.Stop())
	require.Same(t, err, p.Stop())
	require.EqualError(t, p.Start(), "process already started")
}

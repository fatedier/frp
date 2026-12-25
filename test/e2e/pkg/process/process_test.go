package process

import (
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

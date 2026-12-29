// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package log

import (
	"bytes"
	"sync"
	"testing"

	"github.com/fatedier/golib/log"
	"github.com/stretchr/testify/require"
)

func TestIsLevelEnabled(t *testing.T) {
	require.False(t, IsLevelEnabled(DebugLevel))
	require.True(t, IsLevelEnabled(InfoLevel))

	var output bytes.Buffer
	t.Cleanup(SetLogger(TraceLevel, log.WithOutput(&output)))
	for _, tc := range []struct {
		name  string
		level log.Level
	}{
		{"TRACE", TraceLevel},
		{"debug", DebugLevel},
		{"info", InfoLevel},
		{"warn", WarnLevel},
		{"error", ErrorLevel},
		{"invalid", InfoLevel},
	} {
		InitLogger("console", tc.name, 0, true)
		for level := TraceLevel; level <= ErrorLevel; level++ {
			output.Reset()
			Logf(level, 0, "test")
			require.Equal(t, tc.level.Enabled(level), IsLevelEnabled(level), "%s at %s", level, tc.name)
			require.Equal(t, IsLevelEnabled(level), output.Len() > 0, "%s at %s", level, tc.name)
		}
	}
}

func TestConcurrentLevelUpdates(t *testing.T) {
	t.Cleanup(SetLogger(InfoLevel))
	var wg sync.WaitGroup
	for _, name := range []string{"debug", "error"} {
		wg.Go(func() {
			for range 1000 {
				InitLogger("console", name, 0, true)
			}
		})
	}
	wg.Go(func() {
		for range 1000 {
			if IsLevelEnabled(TraceLevel) || !IsLevelEnabled(ErrorLevel) {
				t.Error("unexpected level during update")
				return
			}
		}
	})
	wg.Wait()
}

func TestWriteLoggerDisabled(t *testing.T) {
	p := bytes.Repeat([]byte("message\n"), 16)
	writer := NewWriteLogger(TraceLevel, 0)
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_, _ = writer.Write(p)
	}))
	n, err := writer.Write(p)
	require.NoError(t, err)
	require.Equal(t, len(p), n)
}

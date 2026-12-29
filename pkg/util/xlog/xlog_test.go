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

package xlog

import (
	"bytes"
	"testing"

	goliblog "github.com/fatedier/golib/log"
	"github.com/stretchr/testify/require"

	frplog "github.com/fatedier/frp/pkg/util/log"
)

func TestPrefixIsNotPartOfFormatString(t *testing.T) {
	tests := []struct {
		name string
		log  func(*Logger)
	}{
		{name: "error", log: func(xl *Logger) { xl.Errorf("value [%s]", "ok") }},
		{name: "warn", log: func(xl *Logger) { xl.Warnf("value [%s]", "ok") }},
		{name: "info", log: func(xl *Logger) { xl.Infof("value [%s]", "ok") }},
		{name: "debug", log: func(xl *Logger) { xl.Debugf("value [%s]", "ok") }},
		{name: "trace", log: func(xl *Logger) { xl.Tracef("value [%s]", "ok") }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureLogs(t)

			tt.log(New().AppendPrefix("%1000000s"))

			require.Contains(t, output.String(), "[%1000000s] value [ok]")
			require.Less(t, output.Len(), 1024)
		})
	}
}

func TestFormattingSemanticsArePreserved(t *testing.T) {
	output := captureLogs(t)
	xl := New().AppendPrefix("run")

	xl.Infof("%[2]s %[1]s", "first", "second")
	xl.Infof("100% complete")

	require.Contains(t, output.String(), "[run] second first")
	require.Contains(t, output.String(), "[run] 100% complete")
}

func TestSpawnSharesOnlyRenderedPrefix(t *testing.T) {
	parent := New().AppendPrefix("first").AppendPrefix("second")
	parent.AddPrefix(LogPrefix{Name: "id", Value: "run", Priority: 1})
	child := parent.Spawn()
	require.Same(t, parent.prefixString.Load(), child.prefixString.Load())
	require.Equal(t, "[run] [first] [second] ", child.getPrefixString())

	parent.AddPrefix(LogPrefix{Name: "id", Value: "parent", Priority: 20}).AppendPrefix("p")
	child.AddPrefix(LogPrefix{Name: "first", Value: "child"}).AppendPrefix("c")
	require.Equal(t, "[first] [second] [p] [parent] ", parent.getPrefixString())
	require.Equal(t, "[run] [child] [second] [c] ", child.getPrefixString())

	old := child.ResetPrefixes()
	old[0].Value = "changed"
	parent.AppendPrefix("more")
	require.Equal(t, "[first] [second] [p] [more] [parent] ", parent.getPrefixString())
	require.Empty(t, child.getPrefixString())
	child.AppendPrefix("new")
	parent.ResetPrefixes()
	require.Equal(t, "[new] ", child.getPrefixString())
}

func TestSpawnEmptyAndReset(t *testing.T) {
	parent := New()
	for range 2 {
		child := parent.Spawn()
		require.Nil(t, child.prefixString.Load())
		require.Empty(t, child.getPrefixString())
		child.AppendPrefix("child")
		parent.AppendPrefix("parent")
		require.Equal(t, "[parent] ", parent.getPrefixString())
		require.Equal(t, "[child] ", child.getPrefixString())
		parent.ResetPrefixes()
	}
}

func TestLoggerLevelGuards(t *testing.T) {
	xl := New()
	require.False(t, xl.IsTraceEnabled())
	require.False(t, xl.IsDebugEnabled())
	t.Cleanup(frplog.SetLogger(frplog.DebugLevel))
	require.False(t, xl.IsTraceEnabled())
	require.True(t, xl.IsDebugEnabled())
	restore := frplog.SetLogger(frplog.TraceLevel)
	require.True(t, xl.IsTraceEnabled())
	require.True(t, xl.IsDebugEnabled())
	restore()
	require.False(t, xl.IsTraceEnabled())
	require.True(t, xl.IsDebugEnabled())
}

func TestLogWriter(t *testing.T) {
	xl := New().AppendPrefix("run")
	output := captureLogs(t)
	p := []byte(" \t100% complete\n")
	for _, tc := range []struct {
		writer LogWriter
		level  goliblog.Level
	}{
		{NewTraceWriter(xl), frplog.TraceLevel},
		{NewDebugWriter(xl), frplog.DebugLevel},
		{NewInfoWriter(xl), frplog.InfoLevel},
		{NewWarnWriter(xl), frplog.WarnLevel},
		{NewErrorWriter(xl), frplog.ErrorLevel},
	} {
		output.Reset()
		require.Equal(t, tc.level, tc.writer.level)
		n, err := tc.writer.Write(p)
		require.NoError(t, err)
		require.Equal(t, len(p), n)
		require.Contains(t, output.String(), tc.level.LogPrefix()+" [run] 100% complete\n")
	}
}

func TestLogWriterDisabled(t *testing.T) {
	p := bytes.Repeat([]byte(" message "), 16)
	writer := NewTraceWriter(New())
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_, _ = writer.Write(p)
	}))
	for _, w := range []LogWriter{writer, NewDebugWriter(New()), {}} {
		n, err := w.Write(p)
		require.NoError(t, err)
		require.Equal(t, len(p), n)
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()

	output := bytes.NewBuffer(nil)
	t.Cleanup(frplog.SetLogger(goliblog.TraceLevel,
		goliblog.WithOutput(output),
		goliblog.WithCaller(false),
	))
	return output
}

func BenchmarkLoggerSpawn(b *testing.B) {
	xl := New().AppendPrefix("run").AppendPrefix("proxy").AppendPrefix("connection")
	b.ReportAllocs()
	for b.Loop() {
		xl.Spawn()
	}
}

func BenchmarkLogWriterDisabled(b *testing.B) {
	writer := NewTraceWriter(New())
	p := []byte("  a trace message longer than 32 bytes with trailing whitespace\n")
	b.ReportAllocs()
	for b.Loop() {
		_, _ = writer.Write(p)
	}
}

func BenchmarkDisabledLogGuard(b *testing.B) {
	xl := New()
	b.Run("Trace", func(b *testing.B) {
		for b.Loop() {
			if xl.IsTraceEnabled() {
				xl.Tracef("trace")
			}
		}
	})
	b.Run("Debug", func(b *testing.B) {
		for b.Loop() {
			if xl.IsDebugEnabled() {
				xl.Debugf("debug")
			}
		}
	})
}

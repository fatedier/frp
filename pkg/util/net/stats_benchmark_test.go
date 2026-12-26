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

package net

import (
	"net"
	"sync"
	"testing"
	"time"
)

type noopStatsBenchConn struct{}

func (*noopStatsBenchConn) Read(p []byte) (int, error)       { return len(p), nil }
func (*noopStatsBenchConn) Write(p []byte) (int, error)      { return len(p), nil }
func (*noopStatsBenchConn) Close() error                     { return nil }
func (*noopStatsBenchConn) LocalAddr() net.Addr              { return nil }
func (*noopStatsBenchConn) RemoteAddr() net.Addr             { return nil }
func (*noopStatsBenchConn) SetDeadline(time.Time) error      { return nil }
func (*noopStatsBenchConn) SetReadDeadline(time.Time) error  { return nil }
func (*noopStatsBenchConn) SetWriteDeadline(time.Time) error { return nil }

func benchmarkStatsConnSuite(b *testing.B, opts ...StatsOption) {
	const bufSize = 1024
	noopTraffic := func(int64, int64) {}

	b.Run("WrapClose", func(b *testing.B) {
		raw := &noopStatsBenchConn{}
		b.ReportAllocs()
		for b.Loop() {
			if err := WrapStatsConn(raw, noopTraffic, opts...).Close(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Read", func(b *testing.B) {
		conn := WrapStatsConn(&noopStatsBenchConn{}, noopTraffic, opts...)
		defer conn.Close()
		buf := make([]byte, bufSize)
		b.ReportAllocs()
		b.SetBytes(bufSize)
		for b.Loop() {
			if _, err := conn.Read(buf); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Write", func(b *testing.B) {
		conn := WrapStatsConn(&noopStatsBenchConn{}, noopTraffic, opts...)
		defer conn.Close()
		buf := make([]byte, bufSize)
		b.ReportAllocs()
		b.SetBytes(bufSize)
		for b.Loop() {
			if _, err := conn.Write(buf); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("FullDuplex", func(b *testing.B) {
		conn := WrapStatsConn(&noopStatsBenchConn{}, noopTraffic, opts...)
		defer conn.Close()
		rbuf := make([]byte, bufSize)
		wbuf := make([]byte, bufSize)
		b.ReportAllocs()
		b.SetBytes(bufSize)
		b.ResetTimer()
		half := b.N / 2
		rem := b.N - half
		var wg sync.WaitGroup
		wg.Go(func() {
			for range half {
				if _, err := conn.Read(rbuf); err != nil {
					return
				}
			}
		})
		for range rem {
			if _, err := conn.Write(wbuf); err != nil {
				b.Fatal(err)
			}
		}
		wg.Wait()
	})
}

func BenchmarkStatsConn(b *testing.B) {
	b.Run("Default", func(b *testing.B) {
		benchmarkStatsConnSuite(b)
	})
	b.Run("CoarseClock", func(b *testing.B) {
		clock := NewCoarseClock(DefaultCoarseClockResolution)
		defer clock.Stop()
		benchmarkStatsConnSuite(b, WithStatsCoarseClock(clock))
	})
}

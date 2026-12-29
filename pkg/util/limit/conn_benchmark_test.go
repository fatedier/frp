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

package limit

import (
	"net"
	"testing"
)

var limitBenchmarkSink []byte

type limitBenchmarkConn struct {
	net.Conn
	buf []byte
}

func (c *limitBenchmarkConn) Read(p []byte) (int, error)  { return copy(p, c.buf), nil }
func (c *limitBenchmarkConn) Write(p []byte) (int, error) { return copy(c.buf, p), nil }
func (*limitBenchmarkConn) Close() error                  { return nil }

func BenchmarkLimitedConn(b *testing.B) {
	// Exercise normal token accounting with enough bandwidth to avoid waiting.
	limiter := NewBandwidthLimiter(1 << 50)
	raw := &limitBenchmarkConn{buf: make([]byte, 1024)}

	b.Run("WrapClose", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := NewConn(raw, limiter).Close(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Read", func(b *testing.B) {
		conn := NewConn(raw, limiter)
		defer conn.Close()
		dst := make([]byte, len(raw.buf))
		b.ReportAllocs()
		b.SetBytes(int64(len(dst)))
		for b.Loop() {
			if n, err := conn.Read(dst); err != nil || n != len(dst) {
				b.Fatalf("read %d bytes: %v", n, err)
			}
		}
		limitBenchmarkSink = dst
	})

	b.Run("Write", func(b *testing.B) {
		conn := NewConn(raw, limiter)
		defer conn.Close()
		src := make([]byte, len(raw.buf))
		b.ReportAllocs()
		b.SetBytes(int64(len(src)))
		for b.Loop() {
			if n, err := conn.Write(src); err != nil || n != len(src) {
				b.Fatalf("wrote %d bytes: %v", n, err)
			}
		}
		limitBenchmarkSink = raw.buf
	})
}

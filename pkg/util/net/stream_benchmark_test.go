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
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"
)

var streamBenchmarkSink []byte

// Loop back the encoded stream without a peer goroutine or socket deadlines.
type streamBenchmarkConn struct{ bytes.Buffer }

func (*streamBenchmarkConn) Close() error                     { return nil }
func (*streamBenchmarkConn) LocalAddr() net.Addr              { return nil }
func (*streamBenchmarkConn) RemoteAddr() net.Addr             { return nil }
func (*streamBenchmarkConn) SetDeadline(time.Time) error      { return nil }
func (*streamBenchmarkConn) SetReadDeadline(time.Time) error  { return nil }
func (*streamBenchmarkConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkStreamConn(b *testing.B) {
	key := []byte("benchmark-key")
	for _, tc := range []struct {
		name              string
		encrypt, compress bool
	}{
		{"encryption", true, false},
		{"compression", false, true},
		{"encryption+compression", true, true},
	} {
		wrap := func(b *testing.B, conn net.Conn) net.Conn {
			if tc.encrypt {
				var err error
				conn, err = WithEncryptionConn(conn, key)
				if err != nil {
					b.Fatal(err)
				}
			}
			if tc.compress {
				conn = WithCompressionConn(conn)
			}
			return conn
		}

		b.Run(tc.name+"/WrapClose", func(b *testing.B) {
			raw := &streamBenchmarkConn{}
			b.ReportAllocs()
			for b.Loop() {
				if err := wrap(b, raw).Close(); err != nil {
					b.Fatal(err)
				}
			}
		})

		for _, size := range []int{1 << 10, 32 << 10} {
			// Repeat a deterministic block so compression still leaves data to encrypt.
			block := make([]byte, min(size/2, 4096))
			_, _ = rand.NewChaCha8([32]byte{}).Read(block)
			payload := bytes.Repeat(block, size/len(block))

			b.Run(fmt.Sprintf("%s/Write/%dKiB", tc.name, size>>10), func(b *testing.B) {
				raw := &streamBenchmarkConn{}
				conn := wrap(b, raw)
				defer conn.Close()
				if _, err := conn.Write(payload); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					raw.Reset()
					if n, err := conn.Write(payload); err != nil || n != size {
						b.Fatalf("wrote %d bytes: %v", n, err)
					}
				}
				streamBenchmarkSink = raw.Bytes()
			})

			b.Run(fmt.Sprintf("%s/Read/%dKiB", tc.name, size>>10), func(b *testing.B) {
				raw := &streamBenchmarkConn{}
				conn := wrap(b, raw)
				defer conn.Close()
				dst := make([]byte, size)
				// Prime both directions, including the lazy decoder buffers.
				if _, err := conn.Write(payload); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(conn, dst); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					// Refill in bounded batches to preserve cipher state and keep writes out of read timings.
					if raw.Len() == 0 {
						b.StopTimer()
						for range (1 << 20) / size {
							if n, err := conn.Write(payload); err != nil || n != size {
								b.Fatalf("wrote %d bytes: %v", n, err)
							}
						}
						b.StartTimer()
					}
					if _, err := io.ReadFull(conn, dst); err != nil {
						b.Fatal(err)
					}
				}
				if !bytes.Equal(dst, payload) {
					b.Fatal("decoded stream payload mismatch")
				}
				streamBenchmarkSink = dst
			})
		}
	}
}

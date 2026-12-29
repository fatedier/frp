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

package wire

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

var (
	wireBenchmarkFrameSink *Frame
	wireBenchmarkBytesSink []byte
)

func BenchmarkConnReadFrame(b *testing.B) {
	benchmarkConnReadFrame(b, false)
}

func BenchmarkConnReadFrameInto(b *testing.B) {
	benchmarkConnReadFrame(b, true)
}

func benchmarkConnReadFrame(b *testing.B, reuse bool) {
	for _, size := range []int{128, 1024, 32 << 10} {
		b.Run(fmt.Sprintf("payload-%d", size), func(b *testing.B) {
			frame := &Frame{Type: FrameTypeMessage, Payload: bytes.Repeat([]byte{0x5a}, size)}
			var encoded bytes.Buffer
			if err := NewConn(&encoded).WriteFrame(frame); err != nil {
				b.Fatal(err)
			}
			var src bytes.Reader
			conn := NewConn(struct {
				io.Reader
				io.Writer
			}{&src, io.Discard})

			var got *Frame
			var value Frame
			var buf []byte
			var err error
			b.ReportAllocs()
			b.SetBytes(int64(encoded.Len()))
			for b.Loop() {
				src.Reset(encoded.Bytes())
				if reuse {
					value, buf, err = conn.ReadFrameInto(buf)
					got = &value
				} else {
					got, err = conn.ReadFrame()
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			if got.Type != frame.Type || !bytes.Equal(got.Payload, frame.Payload) {
				b.Fatal("decoded frame mismatch")
			}
			wireBenchmarkFrameSink = got
		})
	}
}

func BenchmarkConnWriteFrame(b *testing.B) {
	for _, size := range []int{128, 1024, 32 << 10} {
		b.Run(fmt.Sprintf("payload-%d", size), func(b *testing.B) {
			frame := &Frame{Type: FrameTypeMessage, Payload: bytes.Repeat([]byte{0x5a}, size)}
			var buf countingBuffer
			conn := NewConn(&buf)
			if err := conn.WriteFrame(frame); err != nil {
				b.Fatal(err)
			}
			buf.writes = 0
			b.ReportAllocs()
			b.SetBytes(int64(buf.Len()))
			for b.Loop() {
				buf.Reset()
				if err := conn.WriteFrame(frame); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(buf.writes)/float64(b.N), "writes/op")
			wireBenchmarkBytesSink = buf.Bytes()
		})
	}
}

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

package msg

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/proto/wire"
)

var (
	v2BenchmarkFrameSink   *wire.Frame
	v2BenchmarkMessageSink Message
	v2BenchmarkBytesSink   []byte
)

type v2BenchmarkCase struct {
	name string
	msg  Message
}

func v2BenchmarkCases() []v2BenchmarkCase {
	return []v2BenchmarkCase{
		{"StartWorkConn", &StartWorkConn{
			ProxyName: "web", SrcAddr: "192.0.2.1", SrcPort: 12345,
			DstAddr: "192.0.2.2", DstPort: 443,
		}},
		{"NewWorkConn", &NewWorkConn{RunID: "0123456789abcdef", PrivilegeKey: "benchmark-key", Timestamp: 1770000000}},
		{"Ping", &Ping{Timestamp: 1770000000}},
	}
}

func BenchmarkEncodeV2MessageFrame(b *testing.B) {
	for _, tc := range v2BenchmarkCases() {
		b.Run(tc.name, func(b *testing.B) {
			var frame *wire.Frame
			var err error
			b.ReportAllocs()
			for b.Loop() {
				frame, err = EncodeV2MessageFrame(tc.msg)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.SetBytes(int64(len(frame.Payload)))
			v2BenchmarkFrameSink = frame
		})
	}
}

func BenchmarkDecodeV2MessageFrame(b *testing.B) {
	for _, tc := range v2BenchmarkCases() {
		b.Run(tc.name, func(b *testing.B) {
			frame, err := EncodeV2MessageFrame(tc.msg)
			require.NoError(b, err)

			var decoded Message
			b.ReportAllocs()
			b.SetBytes(int64(len(frame.Payload)))
			for b.Loop() {
				decoded, err = DecodeV2MessageFrame(frame)
				if err != nil {
					b.Fatal(err)
				}
			}
			require.Equal(b, tc.msg, decoded)
			v2BenchmarkMessageSink = decoded
		})
	}
}

func BenchmarkV2ReadWriter(b *testing.B) {
	for _, tc := range v2BenchmarkCases() {
		b.Run("WriteMsg/"+tc.name, func(b *testing.B) {
			var buf countingBuffer
			rw := NewV2ReadWriter(&buf)
			require.NoError(b, rw.WriteMsg(tc.msg))
			buf.writes = 0
			b.ReportAllocs()
			b.SetBytes(int64(buf.Len()))
			for b.Loop() {
				buf.Reset()
				if err := rw.WriteMsg(tc.msg); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(buf.writes)/float64(b.N), "writes/op")
			v2BenchmarkBytesSink = buf.Bytes()
		})

		b.Run("ReadMsg/"+tc.name, func(b *testing.B) {
			var encoded bytes.Buffer
			require.NoError(b, NewV2ReadWriter(&encoded).WriteMsg(tc.msg))
			stream := &udpBenchmarkReadWriter{}
			rw := NewV2ReadWriter(stream)

			var decoded Message
			var err error
			b.ReportAllocs()
			b.SetBytes(int64(encoded.Len()))
			for b.Loop() {
				stream.Reset(encoded.Bytes())
				decoded, err = rw.ReadMsg()
				if err != nil {
					b.Fatal(err)
				}
			}
			require.Equal(b, tc.msg, decoded)
			v2BenchmarkMessageSink = decoded
		})
	}
}

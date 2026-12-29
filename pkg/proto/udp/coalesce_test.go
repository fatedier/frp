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

package udp

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
)

type coalesceTestRW struct {
	io.Reader
	write func([]byte) (int, error)
}

func (rw *coalesceTestRW) Write(p []byte) (int, error) { return rw.write(p) }

// Use the content itself as the encoded frame to exercise exact byte boundaries.
func writeRawBatch(w *CoalesceWriter, frames ...[]byte) error {
	pkts := make([]*msg.UDPPacket, len(frames))
	for i, frame := range frames {
		pkts[i] = &msg.UDPPacket{Content: frame}
	}
	return w.WriteBatch(pkts, func(pkt *msg.UDPPacket) error {
		_, err := w.Write(pkt.Content)
		return err
	})
}

func TestCoalescePassThrough(t *testing.T) {
	src := bytes.NewBufferString("read")
	frame := []byte("packet")
	calls := 0
	w := NewCoalesceWriter(&coalesceTestRW{Reader: src, write: func(p []byte) (int, error) {
		calls++
		require.Same(t, &frame[0], &p[0])
		return len(p), nil
	}})
	buf := make([]byte, 1)
	n, err := w.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, "r", string(buf))
	require.Equal(t, "ead", src.String())

	n, err = w.Write(frame)
	require.NoError(t, err)
	require.Equal(t, len(frame), n)
	require.Equal(t, 1, calls)
	require.NoError(t, writeRawBatch(w, frame))
	require.Equal(t, 2, calls)
	require.Nil(t, w.buf)
}

func TestCoalesceBoundaries(t *testing.T) {
	const limit = 16372
	require.Equal(t, limit, CoalesceMaxBytes)
	for _, tc := range []struct {
		name   string
		sizes  []int
		writes []int
	}{
		{"small", []int{1, 2, 3}, []int{6}},
		{"exact fit", []int{1, limit - 1}, []int{limit}},
		{"one over", []int{2, limit - 1}, []int{2, limit - 1}},
		{"exact bypass", []int{1, limit, 2}, []int{1, limit, 2}},
		{"large bypass", []int{1, 2, limit + 1, 3, 4}, []int{3, limit + 1, 7}},
		{"multiple splits", []int{9000, 9000, 9000, 1}, []int{9000, 9000, 9001}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := make([][]byte, len(tc.sizes))
			var bypass []byte
			for i, size := range tc.sizes {
				frames[i] = bytes.Repeat([]byte{byte(i)}, size)
				if size >= limit {
					bypass = frames[i]
				}
			}
			var got bytes.Buffer
			var writes []int
			w := NewCoalesceWriter(&coalesceTestRW{write: func(p []byte) (int, error) {
				if bypass != nil && len(p) == len(bypass) {
					require.Same(t, &bypass[0], &p[0])
				}
				writes = append(writes, len(p))
				return got.Write(p)
			}})
			require.NoError(t, writeRawBatch(w, frames...))
			require.Equal(t, tc.writes, writes)
			require.Equal(t, bytes.Join(frames, nil), got.Bytes())
			require.LessOrEqual(t, cap(w.buf), limit)
		})
	}
}

func TestCoalesceEncodingError(t *testing.T) {
	var dst bytes.Buffer
	w := NewCoalesceWriter(&dst)
	pkts := []*msg.UDPPacket{{Content: []byte("complete")}, {Content: []byte("partial")}}
	err := w.WriteBatch(pkts, func(pkt *msg.UDPPacket) error {
		_, err := w.Write(pkt.Content)
		require.NoError(t, err)
		if pkt == pkts[1] {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Zero(t, dst.Len())
	require.Empty(t, w.buf)
	_, err = w.Write([]byte("next"))
	require.NoError(t, err)
	require.Equal(t, "next", dst.String())
}

func TestCoalesceWriteErrors(t *testing.T) {
	large := make([]byte, CoalesceMaxBytes)
	small := []byte("packet")
	for _, tc := range []struct {
		name   string
		frames [][]byte
		err    error
	}{
		{"final flush", [][]byte{small, small}, io.ErrClosedPipe},
		{"intermediate flush", [][]byte{small, large[1:]}, io.ErrClosedPipe},
		{"before bypass", [][]byte{small, large}, io.ErrClosedPipe},
		{"short flush", [][]byte{small, small}, nil},
		{"short bypass", [][]byte{large, small}, nil},
		{"short single", [][]byte{small}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var dst bytes.Buffer
			w := NewCoalesceWriter(&coalesceTestRW{write: func(p []byte) (int, error) {
				calls++
				if calls == 1 {
					return len(p) - 1, tc.err
				}
				return dst.Write(p)
			}})
			var written int64
			w.OnFlush = func(n int64) { written += n }
			err := writeRawBatch(w, tc.frames...)
			want := tc.err
			if want == nil {
				want = io.ErrShortWrite
			}
			require.ErrorIs(t, err, want)
			require.Equal(t, 1, calls)
			require.Zero(t, written)
			require.Empty(t, w.buf)
			_, err = w.Write([]byte("next"))
			require.NoError(t, err)
			require.Equal(t, "next", dst.String())
			require.NoError(t, writeRawBatch(w, small, small))
			require.Equal(t, "nextpacketpacket", dst.String())
			require.EqualValues(t, 2*len(small), written)
		})
	}
}

func BenchmarkCoalesce(b *testing.B) {
	addr := &net.UDPAddr{IP: net.IP{192, 0, 2, 1}, Port: 53}
	for _, size := range []int{128, 1200} {
		pkts := make([]*msg.UDPPacket, DefaultMaxBatchPackets)
		for i := range pkts {
			pkts[i] = &msg.UDPPacket{Content: make([]byte, size), RemoteAddr: addr}
		}
		for _, mode := range []string{"direct", "coalesced"} {
			b.Run(fmt.Sprintf("%dB/%s", size, mode), func(b *testing.B) {
				writes := 0
				sink := &coalesceTestRW{write: func(p []byte) (int, error) {
					writes++
					return len(p), nil
				}}
				w := NewCoalesceWriter(sink)
				rw := msg.NewV2BinaryUDPPacketReadWriter(w)
				writePacket := func(pkt *msg.UDPPacket) error { return rw.WriteMsg(pkt) }
				b.ReportAllocs()
				b.SetBytes(int64(len(pkts) * size))
				for b.Loop() {
					if mode == "direct" {
						for _, pkt := range pkts {
							if err := writePacket(pkt); err != nil {
								b.Fatal(err)
							}
						}
					} else if err := w.WriteBatch(pkts, writePacket); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(writes)/float64(b.N), "writes/op")
			})
		}
	}
}

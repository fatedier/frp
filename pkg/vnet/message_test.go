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

package vnet

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

type frameWriter struct {
	bytes.Buffer
	writes int
}

func (w *frameWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

func TestMessageFraming(t *testing.T) {
	for _, size := range []int{1, 258, maxPacketSize, maxMessageSize} {
		payload := bytes.Repeat([]byte{0xa5}, size)
		var w frameWriter
		require.NoError(t, WriteMessage(&w, payload))
		require.Equal(t, 1, w.writes)
		want := binary.LittleEndian.AppendUint32(nil, uint32(size))
		require.Equal(t, append(want, payload...), w.Bytes())

		got, err := ReadMessage(&w)
		require.NoError(t, err)
		require.Equal(t, payload, got)
		require.Zero(t, w.Len())
	}
}

func TestReadMessageErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		frame   []byte
		message string
		cause   error
	}{
		{"empty", nil, "read message length error: EOF", io.EOF},
		{"partial header", []byte{1, 0, 0}, "read message length error: unexpected EOF", io.ErrUnexpectedEOF},
		{"zero length", []byte{0, 0, 0, 0}, "message length is 0", nil},
		{"too large", []byte{1, 0, 16, 0}, "message too large: 1048577 > 1048576", nil},
		{"missing payload", []byte{1, 0, 0, 0}, "read message data error: EOF", io.EOF},
		{"partial payload", []byte{2, 0, 0, 0, 1}, "read message data error: unexpected EOF", io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var header [4]byte
			buf := make([]byte, maxPacketSize)
			for _, read := range []func(io.Reader) ([]byte, error){
				ReadMessage,
				func(r io.Reader) ([]byte, error) { return readMessage(r, &header, buf) },
			} {
				got, err := read(bytes.NewReader(tc.frame))
				require.Nil(t, got)
				require.EqualError(t, err, tc.message)
				if tc.cause != nil {
					require.ErrorIs(t, err, tc.cause)
				}
			}
		})
	}
}

type shortWriter struct{ err error }

func (w shortWriter) Write(p []byte) (int, error) {
	return len(p) - 1, w.err
}

func TestWriteMessageErrors(t *testing.T) {
	var w frameWriter
	require.EqualError(t, WriteMessage(&w, nil), "message data length is 0")
	require.EqualError(t, WriteMessage(&w, make([]byte, maxMessageSize+1)), "message too large: 1048577 > 1048576")
	require.Zero(t, w.writes)

	err := WriteMessage(shortWriter{io.ErrClosedPipe}, []byte{1})
	require.EqualError(t, err, "write message data error: io: read/write on closed pipe")
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorIs(t, WriteMessage(shortWriter{}, []byte{1}), io.ErrShortWrite)
}

func TestReadMessageReusesBufferAfterLargeMessage(t *testing.T) {
	var input bytes.Buffer
	var header [4]byte
	buf := make([]byte, maxPacketSize)
	for _, size := range []int{maxPacketSize, maxMessageSize, 1} {
		payload := bytes.Repeat([]byte{byte(size)}, size)
		require.NoError(t, WriteMessage(&input, payload))
		data, err := readMessage(&input, &header, buf)
		require.NoError(t, err)
		require.Equal(t, payload, data)
		if size > maxPacketSize {
			require.NotSame(t, &buf[0], &data[0])
		} else {
			require.Same(t, &buf[0], &data[0])
		}
	}
}

func BenchmarkWriteMessage(b *testing.B) {
	data := make([]byte, maxPacketSize)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if err := WriteMessage(io.Discard, data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteFrame(b *testing.B) {
	data := make([]byte, maxPacketSize)
	frame := make([]byte, 4+maxPacketSize)
	b.SetBytes(maxPacketSize)
	b.ReportAllocs()
	for b.Loop() {
		if err := writeFrame(io.Discard, frame, data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadMessage(b *testing.B) {
	var frame bytes.Buffer
	require.NoError(b, WriteMessage(&frame, make([]byte, maxPacketSize)))
	b.Run("Public", func(b *testing.B) {
		var r bytes.Reader
		b.SetBytes(maxPacketSize)
		b.ReportAllocs()
		for b.Loop() {
			r.Reset(frame.Bytes())
			if _, err := ReadMessage(&r); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Reuse", func(b *testing.B) {
		var r bytes.Reader
		var header [4]byte
		buf := make([]byte, maxPacketSize)
		b.SetBytes(maxPacketSize)
		b.ReportAllocs()
		for b.Loop() {
			r.Reset(frame.Bytes())
			if _, err := readMessage(&r, &header, buf); err != nil {
				b.Fatal(err)
			}
		}
	})
}

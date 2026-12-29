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
	"io"

	"github.com/fatedier/frp/pkg/msg"
)

// CoalesceMaxBytes leaves room for a 12-byte yamux header in a 16 KiB TLS record.
const CoalesceMaxBytes = 16*1024 - 12

// CoalesceWriter passes reads through and combines writes only inside a multi-packet
// WriteBatch. All writes on a connection must come from a single sender.
type CoalesceWriter struct {
	rw       io.ReadWriter
	buffered bool
	buf      []byte

	// OnFlush reports payload bytes after each successful batch flush or direct packet write.
	OnFlush      func(int64)
	pendingBytes int64
}

func NewCoalesceWriter(rw io.ReadWriter) *CoalesceWriter {
	return &CoalesceWriter{rw: rw}
}

func (w *CoalesceWriter) Read(p []byte) (int, error) {
	return w.rw.Read(p)
}

func (w *CoalesceWriter) writeDirect(p []byte) (int, error) {
	n, err := w.rw.Write(p)
	if n < len(p) && err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}

func (w *CoalesceWriter) Write(p []byte) (int, error) {
	if !w.buffered {
		return w.writeDirect(p)
	}
	if len(p) > CoalesceMaxBytes-len(w.buf) {
		if err := w.flush(); err != nil {
			return 0, err
		}
	}
	if len(p) >= CoalesceMaxBytes {
		return w.writeDirect(p)
	}
	if w.buf == nil {
		w.buf = make([]byte, 0, CoalesceMaxBytes)
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *CoalesceWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	if _, err := w.writeDirect(w.buf); err != nil {
		return err
	}
	w.buf = w.buf[:0]
	if w.OnFlush != nil {
		w.OnFlush(w.pendingBytes)
		w.pendingBytes = 0
	}
	return nil
}

func (w *CoalesceWriter) reset() {
	w.buffered = false
	w.buf = w.buf[:0]
	w.pendingBytes = 0
}

// WriteBatch encodes packets through the existing message writer backed by w.
// A failed encode or write discards the unflushed tail of the batch.
func (w *CoalesceWriter) WriteBatch(packets []*msg.UDPPacket, writePacket func(*msg.UDPPacket) error) error {
	w.buffered = len(packets) > 1
	defer w.reset()
	for _, pkt := range packets {
		if err := writePacket(pkt); err != nil {
			return err
		}
		// A flush during encoding can only commit earlier packets. Account for
		// this one after encoding succeeds, immediately if it bypassed the buffer.
		if w.OnFlush != nil {
			size := int64(len(pkt.Content))
			if len(w.buf) == 0 {
				w.OnFlush(size)
			} else {
				w.pendingBytes += size
			}
		}
	}
	return w.flush()
}

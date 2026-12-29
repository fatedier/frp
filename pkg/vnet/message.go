// Copyright 2025 The frp Authors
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
	"encoding/binary"
	"fmt"
	"io"

	"github.com/fatedier/golib/pool"
)

// Maximum message size
const (
	maxMessageSize = 1024 * 1024 // 1MB
)

// ReadMessage reads a message prefixed by its 4-byte little-endian length.
func ReadMessage(r io.Reader) ([]byte, error) {
	header := pool.GetBuf(4)
	defer pool.PutBuf(header)
	return readMessage(r, (*[4]byte)(header), nil)
}

// readMessage borrows buf for normal packets. Larger messages get a one-off buffer.
func readMessage(r io.Reader, header *[4]byte, buf []byte) ([]byte, error) {
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, fmt.Errorf("read message length error: %w", err)
	}

	length := binary.LittleEndian.Uint32(header[:])
	if length == 0 {
		return nil, fmt.Errorf("message length is 0")
	}
	if length > maxMessageSize {
		return nil, fmt.Errorf("message too large: %d > %d", length, maxMessageSize)
	}

	if int(length) > cap(buf) {
		buf = make([]byte, length)
	}
	data := buf[:length]
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, fmt.Errorf("read message data error: %w", err)
	}

	return data, nil
}

// WriteMessage writes a length prefix and payload in a single write.
func WriteMessage(w io.Writer, data []byte) error {
	length := len(data)
	if length == 0 {
		return fmt.Errorf("message data length is 0")
	}
	if length > maxMessageSize {
		return fmt.Errorf("message too large: %d > %d", length, maxMessageSize)
	}

	buf := pool.GetBuf(4 + length)
	defer pool.PutBuf(buf)
	return writeFrame(w, buf, data)
}

func writeFrame(w io.Writer, buf, data []byte) error {
	buf = buf[:4+len(data)]
	binary.LittleEndian.PutUint32(buf, uint32(len(data)))
	copy(buf[4:], data)
	n, err := w.Write(buf)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write message data error: %w", err)
	}

	return nil
}

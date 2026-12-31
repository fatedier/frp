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

//go:build unix

package net

import (
	"io"
	"os"
	"syscall"

	"github.com/fatedier/golib/pool"
)

// rawDemandReader reads from a socket and returns the buffer to the pool
// whenever the socket has no data.
type rawDemandReader struct {
	conn syscall.RawConn
	read func(fd uintptr) bool

	buf []byte
	n   int
	err error
}

func newRawDemandReader(src io.Reader) demandReader {
	// Wrapped connections do not implement syscall.Conn, so this never
	// bypasses decryption, buffered data or accounting.
	sc, ok := src.(syscall.Conn)
	if !ok {
		return nil
	}
	conn, err := sc.SyscallConn()
	if err != nil {
		return nil
	}
	r := &rawDemandReader{conn: conn}
	r.read = r.tryRead
	return r
}

func (r *rawDemandReader) next() ([]byte, error) {
	if err := r.conn.Read(r.read); err != nil {
		return nil, err
	}
	switch {
	case r.err != nil:
		return nil, os.NewSyscallError("read", r.err)
	case r.n == 0:
		return nil, io.EOF
	}
	return r.buf[:r.n], nil
}

// tryRead returns false to wait until the socket is readable.
func (r *rawDemandReader) tryRead(fd uintptr) bool {
	if r.buf == nil {
		r.buf = pool.GetBuf(joinBufferSize)
	}
	for {
		r.n, r.err = syscall.Read(int(fd), r.buf)
		if r.err != syscall.EINTR {
			break
		}
	}
	if r.err == syscall.EAGAIN {
		r.release()
		return false
	}
	return true
}

func (r *rawDemandReader) release() {
	if r.buf != nil {
		pool.PutBuf(r.buf)
		r.buf = nil
	}
}

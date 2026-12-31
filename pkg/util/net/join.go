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
	"io"
	"sync"

	libnet "github.com/fatedier/golib/net"
	"github.com/fatedier/golib/pool"
)

const joinBufferSize = 32 * 1024

// Join copies data between c1 and c2 until either direction ends, then closes both.
// Unlike libio.Join, a direction waiting for data does not hold a copy buffer if
// its source can wait without one, so idle connections stay cheap.
func Join(c1, c2 io.ReadWriteCloser) (errs []error) {
	var wait sync.WaitGroup
	recordErrs := make([]error, 2)
	pipe := func(number int, to, from io.ReadWriteCloser) {
		defer to.Close()
		defer from.Close()
		recordErrs[number] = copyOnDemand(to, from)
	}

	wait.Go(func() { pipe(0, c1, c2) })
	pipe(1, c2, c1)
	wait.Wait()

	for _, err := range recordErrs {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// demandReader borrows a pooled buffer only once there is data to read.
type demandReader interface {
	// next returns the data read into the borrowed buffer. The data is valid
	// until the next call.
	next() ([]byte, error)
	release()
}

func copyOnDemand(dst io.Writer, src io.Reader) error {
	r := newDemandReader(src)
	defer r.release()
	for {
		data, readErr := r.next()
		if len(data) > 0 {
			n, err := dst.Write(data)
			if err != nil {
				return err
			}
			if n != len(data) {
				return io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func newDemandReader(src io.Reader) demandReader {
	if c, ok := src.(*ContextConn); ok {
		src = c.Conn
	}
	if c, ok := src.(*libnet.SharedConn); ok {
		return &sharedDemandReader{demandReader: &streamDemandReader{src: c}, conn: c}
	}
	if r := newRawDemandReader(src); r != nil {
		return r
	}
	return &streamDemandReader{src: src}
}

// streamDemandReader waits with an empty Read, which blocks until data arrives on
// yamux and QUIC streams. Other readers return at once and wait in the next Read,
// holding the buffer.
type streamDemandReader struct {
	src io.Reader
	buf []byte
}

func (r *streamDemandReader) next() ([]byte, error) {
	r.release()
	if _, err := r.src.Read(nil); err != nil {
		return nil, err
	}
	r.buf = pool.GetBuf(joinBufferSize)
	n, err := r.src.Read(r.buf)
	return r.buf[:n], err
}

func (r *streamDemandReader) release() {
	if r.buf != nil {
		pool.PutBuf(r.buf)
		r.buf = nil
	}
}

// sharedDemandReader reads the data kept by a SharedConn, then continues with
// the underlying connection.
type sharedDemandReader struct {
	demandReader
	conn    *libnet.SharedConn
	drained bool
}

func (r *sharedDemandReader) next() ([]byte, error) {
	if r.drained && r.conn != nil {
		r.release()
		r.demandReader = newDemandReader(r.conn.Conn)
		r.conn = nil
	}
	data, err := r.demandReader.next()
	// A short read means that no shared data is left.
	r.drained = len(data) < joinBufferSize
	return data, err
}

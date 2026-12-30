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
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"

	libnet "github.com/fatedier/golib/net"
	"github.com/fatedier/golib/pool"
	fmux "github.com/fatedier/yamux"
)

var errInvalidWrite = errors.New("invalid write result")

type netConnUnwrapper interface {
	NetConn() net.Conn
}

// Join copies data bidirectionally between c1 and c2 until either direction
// finishes, then closes both connections. If the first direction to terminate
// fails with a non-EOF read error, the destination is aborted (TCP RST or
// stream reset) before closing so the peer does not observe a clean EOF on
// truncated data.
func Join(c1, c2 io.ReadWriteCloser) (inCount int64, outCount int64, errs []error) {
	var (
		wait       sync.WaitGroup
		closeOnce  sync.Once
		recordErrs = make([]error, 2)
	)
	pipe := func(number int, to, from io.ReadWriteCloser, count *int64) {
		buf := pool.GetBuf(32 * 1024)
		written, readErr, writeErr := copyWithBuf(to, from, buf)
		pool.PutBuf(buf)

		*count = written
		if writeErr != nil {
			recordErrs[number] = writeErr
		} else {
			recordErrs[number] = readErr
		}

		closeOnce.Do(func() {
			if readErr != nil && writeErr == nil {
				abortConn(to)
			}
			_ = to.Close()
			_ = from.Close()
		})
	}

	wait.Go(func() { pipe(0, c1, c2, &inCount) })
	wait.Go(func() { pipe(1, c2, c1, &outCount) })
	wait.Wait()

	for _, e := range recordErrs {
		if e != nil {
			errs = append(errs, e)
		}
	}
	return inCount, outCount, errs
}

// Use the supplied buffer even when a TCP connection implements WriteTo or ReadFrom.
func copyWithBuf(dst io.Writer, src io.Reader, buf []byte) (written int64, readErr error, writeErr error) {
	for {
		nr, rErr := src.Read(buf)
		if nr > 0 {
			nw, wErr := dst.Write(buf[:nr])
			if nw < 0 || nw > nr {
				nw = 0
				if wErr == nil {
					wErr = errInvalidWrite
				}
			}
			written += int64(nw)
			if wErr != nil {
				return written, nil, wErr
			}
			if nw != nr {
				return written, nil, io.ErrShortWrite
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				rErr = nil
			}
			return written, rErr, nil
		}
	}
}

func abortConn(rwc any) {
	var sawTLS bool
	for curr := rwc; curr != nil; {
		switch c := curr.(type) {
		case *fmux.Stream:
			_ = c.Reset()
			return
		case *wrapQuicStream:
			c.CancelRead(0)
			c.CancelWrite(1)
			return
		case *net.TCPConn:
			_ = c.SetLinger(0)
			if sawTLS {
				// Close before tls.Conn.Close can write a graceful close_notify alert.
				_ = c.Close()
			}
			return
		case *tls.Conn:
			sawTLS = true
			curr = c.NetConn()
		case *libnet.SharedConn:
			curr = c.Conn
		case netConnUnwrapper:
			next := c.NetConn()
			if next == curr {
				return
			}
			curr = next
		default:
			return
		}
	}
}

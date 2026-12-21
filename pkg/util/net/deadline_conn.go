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
	"net"
	"os"
	"sync"
	"time"
)

const readDeadlineConnBufferSize = 32 * 1024

type readDeadlineResult struct {
	n   int
	err error
}

// ReadDeadlineConn implements read deadlines itself instead of forwarding them
// to the underlying connection.
//
// Some readers, such as the snappy reader used by transport.useCompression,
// keep the first error they see and return it from every later Read. Setting a
// read deadline on the connection below them can therefore break the stream for
// good, even though callers like net/http expect to clear the deadline and keep
// reading (for example after aborting a background read on hijack or at the end
// of a request).
//
// ReadDeadlineConn reads from the wrapped connection in one background
// goroutine, so a deadline only makes the pending Read call return a timeout
// error. The background read keeps going, and its data is returned by the next
// Read. Write deadlines are still forwarded to the wrapped connection.
type ReadDeadlineConn struct {
	net.Conn

	readMu  sync.Mutex
	buf     []byte
	pending []byte
	err     error
	reading bool

	reqCh    chan struct{}
	resultCh chan readDeadlineResult

	startOnce sync.Once
	closeOnce sync.Once
	closeCh   chan struct{}

	deadline deadlineSignal
}

func NewReadDeadlineConn(conn net.Conn) *ReadDeadlineConn {
	return &ReadDeadlineConn{
		Conn:     conn,
		reqCh:    make(chan struct{}, 1),
		resultCh: make(chan readDeadlineResult),
		closeCh:  make(chan struct{}),
		deadline: newDeadlineSignal(),
	}
}

func (c *ReadDeadlineConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	if c.err != nil {
		return 0, c.err
	}
	if len(p) == 0 {
		return 0, nil
	}

	select {
	case <-c.closeCh:
		return 0, net.ErrClosed
	case <-c.deadline.wait():
		return 0, os.ErrDeadlineExceeded
	default:
	}

	c.startOnce.Do(func() {
		c.buf = make([]byte, readDeadlineConnBufferSize)
		go c.readLoop()
	})
	if !c.reading {
		c.reading = true
		c.reqCh <- struct{}{}
	}

	select {
	case res := <-c.resultCh:
		c.reading = false
		n := copy(p, c.buf[:res.n])
		c.pending = c.buf[n:res.n]
		c.err = res.err
		if len(c.pending) > 0 {
			return n, nil
		}
		return n, res.err
	case <-c.deadline.wait():
		return 0, os.ErrDeadlineExceeded
	case <-c.closeCh:
		return 0, net.ErrClosed
	}
}

// readLoop does one read on the wrapped connection for each request. c.buf is
// only written here while Read is not copying from it: a new request is only
// sent once the previous result has been fully consumed.
func (c *ReadDeadlineConn) readLoop() {
	for {
		select {
		case <-c.reqCh:
		case <-c.closeCh:
			return
		}
		n, err := c.Conn.Read(c.buf)
		select {
		case c.resultCh <- readDeadlineResult{n: n, err: err}:
		case <-c.closeCh:
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *ReadDeadlineConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closeCh)
	})
	return c.Conn.Close()
}

func (c *ReadDeadlineConn) SetDeadline(t time.Time) error {
	c.deadline.set(t)
	return c.SetWriteDeadline(t)
}

func (c *ReadDeadlineConn) SetReadDeadline(t time.Time) error {
	c.deadline.set(t)
	return nil
}

// deadlineSignal is closed when the deadline passes. It follows the
// pipeDeadline helper used by net.Pipe.
type deadlineSignal struct {
	mu     sync.Mutex
	timer  *time.Timer
	cancel chan struct{}
}

func newDeadlineSignal() deadlineSignal {
	return deadlineSignal{cancel: make(chan struct{})}
}

func (d *deadlineSignal) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.timer != nil && !d.timer.Stop() {
		<-d.cancel // Wait for the timer callback to finish and close cancel.
	}
	d.timer = nil

	closed := isClosedChan(d.cancel)
	if t.IsZero() {
		if closed {
			d.cancel = make(chan struct{})
		}
		return
	}

	if dur := time.Until(t); dur > 0 {
		if closed {
			d.cancel = make(chan struct{})
		}
		cancel := d.cancel
		d.timer = time.AfterFunc(dur, func() {
			close(cancel)
		})
		return
	}

	if !closed {
		close(d.cancel)
	}
}

func (d *deadlineSignal) wait() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancel
}

func isClosedChan(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

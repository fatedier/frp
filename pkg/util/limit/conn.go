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

package limit

import (
	"context"
	"io"
	"net"

	"golang.org/x/time/rate"
)

// NewConn limits both directions of conn. Deadlines apply to the underlying
// connection, while Close also interrupts waits for bandwidth.
func NewConn(conn net.Conn, limiter *rate.Limiter) net.Conn {
	if limiter == nil {
		return conn
	}
	closeCtx, cancel := context.WithCancel(context.Background())
	return &limitedConn{Conn: conn, limiter: limiter, closeCtx: closeCtx, cancel: cancel}
}

type limitedConn struct {
	net.Conn
	limiter  *rate.Limiter
	closeCtx context.Context
	cancel   context.CancelFunc
}

func (c *limitedConn) Read(p []byte) (int, error) {
	b := c.limiter.Burst()
	if b <= 0 {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, invalidBurstError(b)
	}
	n, err := c.Conn.Read(p[:min(len(p), b)])
	if err != nil {
		return n, err
	}
	return n, c.limiter.WaitN(c.closeCtx, n)
}

func (c *limitedConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b := c.limiter.Burst()
	if b <= 0 {
		return 0, invalidBurstError(b)
	}
	written := 0
	for len(p) > 0 {
		size := min(len(p), b)
		if err := c.limiter.WaitN(c.closeCtx, size); err != nil {
			return written, err
		}
		n, err := c.Conn.Write(p[:size])
		written += n
		if err != nil {
			return written, err
		}
		if n != size {
			return written, io.ErrShortWrite
		}
		p = p[size:]
	}
	return written, nil
}

func (c *limitedConn) Close() error {
	c.cancel()
	return c.Conn.Close()
}

func (c *limitedConn) NetConn() net.Conn {
	return c.Conn
}

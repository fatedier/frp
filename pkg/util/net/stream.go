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
	"crypto/cipher"
	"io"
	"net"
	"sync"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	fmux "github.com/fatedier/yamux"
)

// NewYamuxConfig lets busy streams grow their receive windows up to 6 MiB.
func NewYamuxConfig(keepAliveInterval time.Duration, logOutput io.Writer) *fmux.Config {
	cfg := fmux.DefaultConfig()
	cfg.InitialStreamWindowSize = 512 * 1024
	cfg.MaxStreamWindowSize = 6 * 1024 * 1024
	cfg.KeepAliveInterval = keepAliveInterval
	// Bound probes by the interval without shortening transport write deadlines.
	if keepAliveInterval > 0 && keepAliveInterval < cfg.ConnectionWriteTimeout {
		cfg.KeepAliveTimeout = keepAliveInterval
	}
	cfg.LogOutput = logOutput
	return cfg
}

// WithEncryptionConn encrypts the stream and leaves deadlines and addresses on conn.
func WithEncryptionConn(conn net.Conn, key []byte) (net.Conn, error) {
	block, err := libcrypto.NewBlock(key)
	if err != nil {
		return nil, err
	}
	return WithEncryptionBlockConn(conn, block)
}

// WithEncryptionBlockConn creates a fresh stream using a shared block from libcrypto.NewBlock.
func WithEncryptionBlockConn(conn net.Conn, block cipher.Block) (net.Conn, error) {
	rwc, err := libio.WithEncryptionBlock(conn, block)
	if err != nil {
		return nil, err
	}
	return &encryptedConn{Conn: conn, rwc: rwc}, nil
}

type encryptedConn struct {
	net.Conn
	rwc io.ReadWriteCloser

	// Each cipher direction is stateful. Close must be able to interrupt both.
	readMu, writeMu sync.Mutex
}

func (c *encryptedConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	return c.rwc.Read(p)
}

func (c *encryptedConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.rwc.Write(p)
}

func (c *encryptedConn) Close() error {
	return c.rwc.Close()
}

func (c *encryptedConn) NetConn() net.Conn {
	return c.Conn
}

// WithCompressionConn returns a compressed connection that recycles its codec on Close.
func WithCompressionConn(conn net.Conn) net.Conn {
	rwc, recycle := libio.WithCompressionFromPool(conn)
	return &compressedConn{Conn: conn, rwc: rwc, recycle: recycle}
}

type compressedConn struct {
	net.Conn
	rwc       io.ReadWriteCloser
	recycle   func()
	closeOnce sync.Once
	closeErr  error

	deadlineMu sync.Mutex
	closing    bool
}

func (c *compressedConn) Read(p []byte) (int, error) {
	n, err := c.rwc.Read(p)
	if e, ok := err.(net.Error); ok && e.Timeout() {
		// Report shutdown to callers that would otherwise retry a timed-out read.
		c.deadlineMu.Lock()
		if c.closing {
			err = io.ErrClosedPipe
		}
		c.deadlineMu.Unlock()
	}
	return n, err
}

func (c *compressedConn) Write(p []byte) (int, error) {
	return c.rwc.Write(p)
}

func (c *compressedConn) SetDeadline(t time.Time) error {
	return c.setDeadline(c.Conn.SetDeadline, t)
}

func (c *compressedConn) SetReadDeadline(t time.Time) error {
	return c.setDeadline(c.Conn.SetReadDeadline, t)
}

func (c *compressedConn) SetWriteDeadline(t time.Time) error {
	return c.setDeadline(c.Conn.SetWriteDeadline, t)
}

func (c *compressedConn) setDeadline(set func(time.Time) error, t time.Time) error {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.closing {
		return net.ErrClosed
	}
	return set(t)
}

func (c *compressedConn) Close() error {
	c.closeOnce.Do(func() {
		// Finish any pending deadline update and prevent later ones from undoing shutdown.
		c.deadlineMu.Lock()
		c.closing = true
		c.deadlineMu.Unlock()

		// Yamux Close only sends a FIN. Interrupt reads before waiting for it,
		// but leave writes available for the transport's graceful close.
		past := time.Unix(1, 0)
		_ = c.Conn.SetReadDeadline(past)
		c.closeErr = c.rwc.Close()
		// A flow-controlled write may still be waiting when the send side closes.
		_ = c.Conn.SetWriteDeadline(past)
		c.recycle()
	})
	return c.closeErr
}

func (c *compressedConn) NetConn() net.Conn {
	return c.Conn
}

// WithRemoteAddr overrides conn's remote address when addr is non-nil.
func WithRemoteAddr(conn net.Conn, addr net.Addr) net.Conn {
	if addr == nil {
		return conn
	}
	return &remoteAddrConn{Conn: conn, addr: addr}
}

type remoteAddrConn struct {
	net.Conn
	addr net.Addr
}

func (c *remoteAddrConn) RemoteAddr() net.Addr {
	return c.addr
}

func (c *remoteAddrConn) NetConn() net.Conn {
	return c.Conn
}

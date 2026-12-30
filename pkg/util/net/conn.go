// Copyright 2016 fatedier, fatedier@gmail.com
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
	"context"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	quic "github.com/quic-go/quic-go"
	"golang.org/x/sys/cpu"

	"github.com/fatedier/frp/pkg/util/xlog"
)

type ContextGetter interface {
	Context() context.Context
}

type ContextSetter interface {
	WithContext(ctx context.Context)
}

func NewLogFromConn(conn net.Conn) *xlog.Logger {
	if c, ok := conn.(ContextGetter); ok {
		return xlog.FromContextSafe(c.Context())
	}
	return xlog.New()
}

func NewContextFromConn(conn net.Conn) context.Context {
	if c, ok := conn.(ContextGetter); ok {
		return c.Context()
	}
	return context.Background()
}

// ContextConn is the connection with context
type ContextConn struct {
	net.Conn

	ctx context.Context
}

func NewContextConn(ctx context.Context, c net.Conn) *ContextConn {
	return &ContextConn{
		Conn: c,
		ctx:  ctx,
	}
}

func (c *ContextConn) WithContext(ctx context.Context) {
	c.ctx = ctx
}

func (c *ContextConn) Context() context.Context {
	return c.ctx
}

func (c *ContextConn) NetConn() net.Conn {
	return c.Conn
}

type WrapReadWriteCloserConn struct {
	io.ReadWriteCloser

	underConn net.Conn

	remoteAddr net.Addr
}

// WrapReadWriteCloserToConn adapts an io.ReadWriteCloser to net.Conn using
// underConn for addresses, deadlines, and NetConn unwrapping. Callers must
// only pass an underConn exclusively owned by rwc (never a shared multiplexed
// transport connection).
func WrapReadWriteCloserToConn(rwc io.ReadWriteCloser, underConn net.Conn) *WrapReadWriteCloserConn {
	return &WrapReadWriteCloserConn{
		ReadWriteCloser: rwc,
		underConn:       underConn,
	}
}

func (conn *WrapReadWriteCloserConn) LocalAddr() net.Addr {
	if conn.underConn != nil {
		return conn.underConn.LocalAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *WrapReadWriteCloserConn) SetRemoteAddr(addr net.Addr) {
	conn.remoteAddr = addr
}

func (conn *WrapReadWriteCloserConn) RemoteAddr() net.Addr {
	if conn.remoteAddr != nil {
		return conn.remoteAddr
	}
	if conn.underConn != nil {
		return conn.underConn.RemoteAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *WrapReadWriteCloserConn) SetDeadline(t time.Time) error {
	if conn.underConn != nil {
		return conn.underConn.SetDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "wrap", Source: nil, Addr: nil, Err: errors.New("deadline not supported")}
}

func (conn *WrapReadWriteCloserConn) SetReadDeadline(t time.Time) error {
	if conn.underConn != nil {
		return conn.underConn.SetReadDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "wrap", Source: nil, Addr: nil, Err: errors.New("deadline not supported")}
}

func (conn *WrapReadWriteCloserConn) SetWriteDeadline(t time.Time) error {
	if conn.underConn != nil {
		return conn.underConn.SetWriteDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "wrap", Source: nil, Addr: nil, Err: errors.New("deadline not supported")}
}

func (conn *WrapReadWriteCloserConn) NetConn() net.Conn {
	return conn.underConn
}

type CloseNotifyConn struct {
	net.Conn

	// 1 means closed
	closeFlag atomic.Int32

	closeFn func(error)
}

// closeFn will be only called once with the error (nil if Close() was called, non-nil if CloseWithError() was called)
func WrapCloseNotifyConn(c net.Conn, closeFn func(error)) *CloseNotifyConn {
	return &CloseNotifyConn{
		Conn:    c,
		closeFn: closeFn,
	}
}

func (cc *CloseNotifyConn) Close() (err error) {
	pflag := cc.closeFlag.Swap(1)
	if pflag == 0 {
		err = cc.Conn.Close()
		if cc.closeFn != nil {
			cc.closeFn(nil)
		}
	}
	return
}

// CloseWithError closes the connection and passes the error to the close callback.
func (cc *CloseNotifyConn) CloseWithError(err error) error {
	pflag := cc.closeFlag.Swap(1)
	if pflag == 0 {
		closeErr := cc.Conn.Close()
		if cc.closeFn != nil {
			cc.closeFn(err)
		}
		return closeErr
	}
	return nil
}

func (cc *CloseNotifyConn) NetConn() net.Conn {
	return cc.Conn
}

const (
	DefaultStatsReportInterval   = 5 * time.Second
	DefaultCoarseClockResolution = time.Second
)

// CoarseClock maintains a cached monotonic elapsed nanosecond counter updated
// periodically by a single background goroutine. Call Stop when the owning
// service shuts down to release its ticker and goroutine.
type CoarseClock struct {
	start time.Time

	_       cpu.CacheLinePad
	nowNano atomic.Int64 // monotonic elapsed nanoseconds since start

	_        cpu.CacheLinePad
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// NewCoarseClock starts a shared coarse monotonic clock that refreshes at the
// given resolution. A non-positive resolution defaults to DefaultCoarseClockResolution.
func NewCoarseClock(resolution time.Duration) *CoarseClock {
	if resolution <= 0 {
		resolution = DefaultCoarseClockResolution
	}
	c := &CoarseClock{
		start:  time.Now(),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	go c.run(resolution)
	return c
}

func (c *CoarseClock) run(resolution time.Duration) {
	defer close(c.doneCh)
	ticker := time.NewTicker(resolution)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.nowNano.Store(int64(time.Since(c.start)))
		case <-c.stopCh:
			return
		}
	}
}

// NowNano returns monotonic elapsed nanoseconds since the clock was created.
func (c *CoarseClock) NowNano() int64 {
	return c.nowNano.Load()
}

// Stop stops the background ticker goroutine and waits for it to exit.
// It is safe to call multiple times or on a nil receiver.
func (c *CoarseClock) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.stopCh)
	})
	<-c.doneCh
}

type StatsOption func(*StatsReadWriteCloser)

// WithStatsReportInterval configures how often incremental traffic deltas are
// reported during Read and Write. A non-positive duration reports only on Close.
func WithStatsReportInterval(d time.Duration) StatsOption {
	return func(s *StatsReadWriteCloser) {
		s.reportIntervalNs = d.Nanoseconds()
	}
}

// WithStatsCloseFunc configures a callback invoked at most once when Close runs.
func WithStatsCloseFunc(fn func()) StatsOption {
	return func(s *StatsReadWriteCloser) {
		s.onClose = fn
	}
}

// WithStatsCoarseClock configures a shared coarse monotonic clock used to
// throttle periodic traffic reports on Read and Write without calling time.Now
// on every I/O operation. A nil clock falls back to time.Now.
func WithStatsCoarseClock(clock *CoarseClock) StatsOption {
	return func(s *StatsReadWriteCloser) {
		s.coarseClock = clock
	}
}

func withStatsNowFunc(fn func() time.Time) StatsOption {
	return func(s *StatsReadWriteCloser) {
		if fn != nil {
			s.coarseClock = nil
			s.now = fn
		}
	}
}

// StatsReadWriteCloser tracks Read/Write byte deltas with lock-free atomics and
// reports them at most once per reportInterval during active I/O, flushing any
// remainder on Close.
type StatsReadWriteCloser struct {
	// Read-only configuration fields (set once during construction).
	io.ReadWriteCloser
	onTraffic        func(readDelta, writeDelta int64)
	onClose          func()
	reportIntervalNs int64
	coarseClock      *CoarseClock
	now              func() time.Time
	startTime        time.Time

	// Isolate Read-side atomic writes from read-only config and Write-side writes.
	_           cpu.CacheLinePad
	pendingRead atomic.Int64

	// Isolate Write-side atomic writes from Read-side writes and flush/close state.
	_            cpu.CacheLinePad
	pendingWrite atomic.Int64

	// Infrequently mutated state (updated at most once per reportInterval or on Close).
	_          cpu.CacheLinePad
	lastReport atomic.Int64 // monotonic nanoseconds (coarseClock epoch or since startTime)
	closed     atomic.Bool
	closeOnce  sync.Once
}

func initStatsReadWriteCloser(
	s *StatsReadWriteCloser,
	rwc io.ReadWriteCloser,
	onTraffic func(readDelta, writeDelta int64),
	opts ...StatsOption,
) {
	s.ReadWriteCloser = rwc
	s.onTraffic = onTraffic
	s.reportIntervalNs = DefaultStatsReportInterval.Nanoseconds()
	s.now = time.Now
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.reportIntervalNs > 0 {
		if s.coarseClock != nil {
			s.lastReport.Store(s.coarseClock.NowNano())
		} else {
			s.startTime = s.now()
		}
	}
}

func WrapStatsReadWriteCloser(
	rwc io.ReadWriteCloser,
	onTraffic func(readDelta, writeDelta int64),
	opts ...StatsOption,
) *StatsReadWriteCloser {
	s := &StatsReadWriteCloser{}
	initStatsReadWriteCloser(s, rwc, onTraffic, opts...)
	return s
}

func (s *StatsReadWriteCloser) Read(p []byte) (n int, err error) {
	n, err = s.ReadWriteCloser.Read(p)
	if n > 0 && s.onTraffic != nil {
		s.pendingRead.Add(int64(n))
		s.maybeFlush()
	}
	return n, err
}

func (s *StatsReadWriteCloser) Write(p []byte) (n int, err error) {
	n, err = s.ReadWriteCloser.Write(p)
	if n > 0 && s.onTraffic != nil {
		s.pendingWrite.Add(int64(n))
		s.maybeFlush()
	}
	return n, err
}

func (s *StatsReadWriteCloser) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		err = s.ReadWriteCloser.Close()
		s.flush()
		if s.onClose != nil {
			s.onClose()
		}
	})
	return err
}

func (s *StatsReadWriteCloser) maybeFlush() {
	if s.closed.Load() {
		s.flush()
		return
	}
	if s.reportIntervalNs <= 0 {
		return
	}
	var elapsed int64
	if s.coarseClock != nil {
		elapsed = s.coarseClock.NowNano()
	} else {
		elapsed = int64(s.now().Sub(s.startTime))
	}
	last := s.lastReport.Load()
	if elapsed-last < s.reportIntervalNs {
		return
	}
	if s.lastReport.CompareAndSwap(last, elapsed) {
		s.flush()
	}
}

func (s *StatsReadWriteCloser) flush() {
	if s.onTraffic == nil {
		return
	}
	readDelta := s.pendingRead.Swap(0)
	writeDelta := s.pendingWrite.Swap(0)
	if readDelta > 0 || writeDelta > 0 {
		s.onTraffic(readDelta, writeDelta)
	}
}

type StatsConn struct {
	net.Conn
	stats StatsReadWriteCloser
}

func WrapStatsConn(
	conn net.Conn,
	onTraffic func(readDelta, writeDelta int64),
	opts ...StatsOption,
) *StatsConn {
	c := &StatsConn{Conn: conn}
	initStatsReadWriteCloser(&c.stats, conn, onTraffic, opts...)
	return c
}

func (c *StatsConn) Read(p []byte) (int, error) {
	return c.stats.Read(p)
}

func (c *StatsConn) Write(p []byte) (int, error) {
	return c.stats.Write(p)
}

func (c *StatsConn) Close() error {
	return c.stats.Close()
}

func (c *StatsConn) NetConn() net.Conn {
	return c.Conn
}

type wrapQuicStream struct {
	*quic.Stream
	c *quic.Conn
}

func QuicStreamToNetConn(s *quic.Stream, c *quic.Conn) net.Conn {
	return &wrapQuicStream{
		Stream: s,
		c:      c,
	}
}

func (conn *wrapQuicStream) LocalAddr() net.Addr {
	if conn.c != nil {
		return conn.c.LocalAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *wrapQuicStream) RemoteAddr() net.Addr {
	if conn.c != nil {
		return conn.c.RemoteAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *wrapQuicStream) Close() error {
	conn.CancelRead(0)
	return conn.Stream.Close()
}

func NewCryptoReadWriter(rw io.ReadWriter, key []byte) (io.ReadWriter, error) {
	block, err := libcrypto.NewBlock(key)
	if err != nil {
		return nil, err
	}
	return NewCryptoReadWriterWithBlock(rw, block)
}

// NewCryptoReadWriterWithBlock creates independent read and write streams for wire v1.
func NewCryptoReadWriterWithBlock(rw io.ReadWriter, block cipher.Block) (io.ReadWriter, error) {
	encReader, err := libcrypto.NewReaderWithBlock(rw, block)
	if err != nil {
		return nil, err
	}
	encWriter, err := libcrypto.NewWriterWithBlock(rw, block)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Writer
	}{
		Reader: encReader,
		Writer: encWriter,
	}, nil
}

type AEADCryptoRole int

const (
	AEADCryptoRoleClient AEADCryptoRole = iota + 1
	AEADCryptoRoleServer
)

const (
	aeadControlHKDFInfoPrefix   = "frp wire v2 control aead"
	aeadDirectionClientToServer = "client-to-server"
	aeadDirectionServerToClient = "server-to-client"
)

// NewAEADCryptoReadWriter wraps rw with framed AEAD encryption for the v2
// control channel. Frames and their order are authenticated, but end-of-stream
// is not: a clean EOF at a frame boundary is returned as normal EOF by the
// underlying AEAD stream. Protocols that need truncation detection for finite
// objects must add their own authenticated final message.
func NewAEADCryptoReadWriter(
	rw io.ReadWriter,
	key []byte,
	role AEADCryptoRole,
	algorithm string,
	transcriptHash []byte,
) (io.ReadWriter, error) {
	clientToServerKey, serverToClientKey, err := deriveAEADControlKeys(key, algorithm, transcriptHash)
	if err != nil {
		return nil, err
	}

	var readKey, writeKey []byte
	switch role {
	case AEADCryptoRoleClient:
		readKey = serverToClientKey
		writeKey = clientToServerKey
	case AEADCryptoRoleServer:
		readKey = clientToServerKey
		writeKey = serverToClientKey
	default:
		return nil, errors.New("invalid aead crypto role")
	}

	encReader, err := libcrypto.NewAEADStreamReader(rw, libcrypto.AEADStreamOptions{
		Algorithm: libcrypto.AEADAlgorithm(algorithm),
		Key:       readKey,
	})
	if err != nil {
		return nil, err
	}
	encWriter, err := libcrypto.NewAEADStreamWriter(rw, libcrypto.AEADStreamOptions{
		Algorithm: libcrypto.AEADAlgorithm(algorithm),
		Key:       writeKey,
	})
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Writer
	}{
		Reader: encReader,
		Writer: encWriter,
	}, nil
}

func deriveAEADControlKeys(key []byte, algorithm string, transcriptHash []byte) (clientToServerKey, serverToClientKey []byte, err error) {
	clientToServerKey, err = deriveAEADControlKey(key, algorithm, transcriptHash, aeadDirectionClientToServer)
	if err != nil {
		return nil, nil, err
	}
	serverToClientKey, err = deriveAEADControlKey(key, algorithm, transcriptHash, aeadDirectionServerToClient)
	if err != nil {
		return nil, nil, err
	}
	return clientToServerKey, serverToClientKey, nil
}

func deriveAEADControlKey(key []byte, algorithm string, transcriptHash []byte, direction string) ([]byte, error) {
	info := aeadControlHKDFInfoPrefix + " " + algorithm + " " + direction
	return hkdf.Key(sha256.New, key, transcriptHash, info, libcrypto.AEADKeySize)
}

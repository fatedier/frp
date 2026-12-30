// Copyright 2017 fatedier, fatedier@gmail.com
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
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/fatedier/frp/pkg/util/log"
)

var (
	errListenerFull        = errors.New("put conn error: listener is full")
	errReservationFinished = errors.New("internal listener reservation already finished")
)

// AcceptWithRetry accepts the next connection from l. It backs off and retries on
// temporary errors, such as running out of file descriptors.
// Before each sleep it calls onRetry with the original error and the delay.
// If onRetry is nil, it logs a warning instead.
func AcceptWithRetry(l net.Listener, onRetry func(err error, delay time.Duration)) (net.Conn, error) {
	var delay time.Duration
	for {
		conn, err := l.Accept()
		if err == nil {
			return conn, nil
		}
		var tempErr interface{ Temporary() bool }
		if !errors.As(err, &tempErr) || !tempErr.Temporary() {
			return conn, err
		}
		delay = min(max(2*delay, 5*time.Millisecond), time.Second)
		if onRetry != nil {
			onRetry(err, delay)
		} else {
			log.Warnf("temporary accept error: %v, retrying in %s", err, delay)
		}
		time.Sleep(delay)
	}
}

// InternalListener is a listener that can be used to accept connections from
// other goroutines.
type InternalListener struct {
	acceptCh chan net.Conn
	reserved int
	closed   bool
	mu       sync.Mutex
}

// InternalListenerReservation holds a reserved queue slot on an InternalListener.
// Call Commit to deliver a connection into the slot or Cancel to release it.
type InternalListenerReservation struct {
	l    *InternalListener
	done bool
}

func NewInternalListener() *InternalListener {
	return &InternalListener{
		acceptCh: make(chan net.Conn, 128),
	}
}

func (l *InternalListener) Accept() (net.Conn, error) {
	conn, ok := <-l.acceptCh
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (l *InternalListener) PutConn(conn net.Conn) error {
	err := l.TryPutConn(conn)
	if err == errListenerFull {
		_ = conn.Close()
		return nil
	}
	return err
}

// TryPutConn leaves ownership with the caller if the listener is closed or full.
func (l *InternalListener) TryPutConn(conn net.Conn) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return fmt.Errorf("put conn error: listener is closed")
	}
	if len(l.acceptCh)+l.reserved >= cap(l.acceptCh) {
		return errListenerFull
	}
	l.acceptCh <- conn
	return nil
}

// Reserve reserves one queue slot without exposing a connection to Accept yet.
// Call Commit to publish a connection into the slot, or Cancel to release it.
func (l *InternalListener) Reserve() (*InternalListenerReservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, fmt.Errorf("put conn error: listener is closed")
	}
	if len(l.acceptCh)+l.reserved >= cap(l.acceptCh) {
		return nil, errListenerFull
	}
	l.reserved++
	return &InternalListenerReservation{l: l}, nil
}

// Commit publishes conn to Accept using the reserved slot.
// If the listener was closed before Commit, Commit returns net.ErrClosed and
// leaves ownership of conn with the caller.
func (r *InternalListenerReservation) Commit(conn net.Conn) error {
	if r == nil {
		return net.ErrClosed
	}
	l := r.l
	l.mu.Lock()
	if r.done {
		l.mu.Unlock()
		return errReservationFinished
	}
	r.done = true
	l.reserved--
	if l.closed {
		l.mu.Unlock()
		return net.ErrClosed
	}
	l.acceptCh <- conn
	l.mu.Unlock()
	return nil
}

// Cancel releases the reserved slot if it has not already been committed or canceled.
// It returns true if this call released an active reservation.
func (r *InternalListenerReservation) Cancel() bool {
	if r == nil {
		return false
	}
	l := r.l
	l.mu.Lock()
	if r.done {
		l.mu.Unlock()
		return false
	}
	r.done = true
	l.reserved--
	l.mu.Unlock()
	return true
}

func (l *InternalListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		close(l.acceptCh)
		l.closed = true
	}
	return nil
}

func (l *InternalListener) Addr() net.Addr {
	return &InternalAddr{}
}

type InternalAddr struct{}

func (ia *InternalAddr) Network() string {
	return "internal"
}

func (ia *InternalAddr) String() string {
	return "internal"
}

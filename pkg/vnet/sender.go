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

package vnet

import (
	"io"
	"sync"
	"sync/atomic"

	"github.com/fatedier/golib/pool"

	"github.com/fatedier/frp/pkg/util/log"
)

const sendQueueSize = 128

type peerSender struct {
	conn  io.ReadWriteCloser
	queue chan []byte

	mu     sync.Mutex // Serializes enqueue with closing the queue.
	closed atomic.Bool
}

func newPeerSender(conn io.ReadWriteCloser) *peerSender {
	s := &peerSender{conn: conn, queue: make(chan []byte, sendQueueSize)}
	go s.writeLoop()
	return s
}

// enqueue takes ownership of pkt only on success.
func (s *peerSender) enqueue(pkt []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return false
	}
	select {
	case s.queue <- pkt:
		return true
	default:
		return false
	}
}

func (s *peerSender) close() {
	s.mu.Lock()
	if s.closed.Swap(true) {
		s.mu.Unlock()
		return
	}
	close(s.queue)
	s.mu.Unlock()

	// Interrupt both the read loop and any blocked write outside the locks.
	s.conn.Close()
}

func (s *peerSender) writeLoop() {
	frame := make([]byte, 4+maxPacketSize)
	for pkt := range s.queue {
		if !s.closed.Load() {
			if len(pkt)+4 > len(frame) {
				frame = make([]byte, 4+len(pkt))
			}
			if err := writeFrame(s.conn, frame, pkt); err != nil && !s.closed.Load() {
				log.Warnf("vnet write to peer error: %v", err)
			}
		}
		pool.PutBuf(pkt)
	}
}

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

package server

import (
	"fmt"
	"sync"
	"time"

	"github.com/fatedier/frp/pkg/util/xlog"
)

var (
	// maxPreLoginStreams is the number of streams a multiplexed session may
	// open before a successful Login. A client needs a single stream to send
	// Login; work and visitor streams are only opened after it reads LoginResp.
	maxPreLoginStreams = 2

	// preLoginTimeout is how long a multiplexed session may exist without a
	// successful Login, measured from the moment the session is created.
	preLoginTimeout = 30 * time.Second
)

// preLoginGate bounds what a single multiplexed session can do before it logs
// in successfully. It counts the streams accepted on the session and closes
// the session when the count exceeds maxPreLoginStreams, or when no Login
// succeeded within preLoginTimeout of the session being created. Everything
// stays unlimited once the login succeeded.
type preLoginGate struct {
	xl         *xlog.Logger
	remoteAddr string
	maxStreams int
	timeout    time.Duration
	closeConn  func()

	mu       sync.Mutex
	accepted int
	loggedIn bool
	done     bool
	timer    *time.Timer
}

func newPreLoginGate(xl *xlog.Logger, remoteAddr string, closeConn func()) *preLoginGate {
	g := &preLoginGate{
		xl:         xl,
		remoteAddr: remoteAddr,
		maxStreams: maxPreLoginStreams,
		timeout:    preLoginTimeout,
		closeConn:  closeConn,
	}
	g.timer = time.AfterFunc(g.timeout, g.onTimeout)
	return g
}

// allowStream reports whether a newly accepted stream may be handled. The
// caller must call it from a single goroutine per session.
func (g *preLoginGate) allowStream() bool {
	g.mu.Lock()
	if g.loggedIn {
		g.mu.Unlock()
		return true
	}
	g.accepted++
	accepted := g.accepted
	g.mu.Unlock()

	if accepted > g.maxStreams {
		g.fail(fmt.Sprintf("accepted %d streams before login, more than the limit of %d", accepted, g.maxStreams))
		return false
	}
	return true
}

// markLoggedIn records that a Login succeeded on the session. It must be
// called before the LoginResp is written: the client may open visitor and
// work streams as soon as it reads that response.
func (g *preLoginGate) markLoggedIn() {
	g.mu.Lock()
	g.loggedIn = true
	g.mu.Unlock()
	g.timer.Stop()
}

// close releases the gate when the session ends.
func (g *preLoginGate) close() {
	g.mu.Lock()
	g.done = true
	g.mu.Unlock()
	g.timer.Stop()
}

func (g *preLoginGate) onTimeout() {
	g.fail(fmt.Sprintf("no successful login within %v", g.timeout))
}

// fail closes the session once if the login deadline or the stream budget is
// exceeded. A session that already logged in is never closed by the gate.
func (g *preLoginGate) fail(reason string) {
	g.mu.Lock()
	if g.done || g.loggedIn {
		g.mu.Unlock()
		return
	}
	g.done = true
	g.mu.Unlock()

	g.timer.Stop()
	g.xl.Warnf("close connection from %s before login: %s", g.remoteAddr, reason)
	g.closeConn()
}

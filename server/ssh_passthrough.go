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
	"context"
	"net"

	libio "github.com/fatedier/golib/io"

	"github.com/fatedier/frp/pkg/util/log"
)

// serveSSHPassthrough accepts only streams matched by the SSH prefix on
// bindPort. A slow backend dial must not block other connections.
func (svr *Service) serveSSHPassthrough() {
	for {
		conn, err := svr.sshPassthroughListener.Accept()
		if err != nil {
			return
		}
		go svr.forwardSSH(conn)
	}
}

// forwardSSH relays the complete stream, including the prefix replayed by
// the mux. The SSH server presents its host key and authenticates the client.
func (svr *Service) forwardSSH(conn net.Conn) {
	dialer := net.Dialer{Timeout: connReadTimeout}
	backend, err := dialer.DialContext(svr.ctx, "tcp", svr.cfg.SSHPassthroughAddr)
	if err != nil {
		_ = conn.Close()
		log.Debugf("dial SSH passthrough target for [%v]: %v", conn.RemoteAddr(), err)
		return
	}
	// A wildcard bind can also accept connections on a local interface IP
	// that was unknown when validating the configuration.
	if backend.RemoteAddr().String() == conn.LocalAddr().String() {
		_ = backend.Close()
		_ = conn.Close()
		return
	}

	// Join closes both sockets when either side finishes. Interrupt it on shutdown.
	stop := context.AfterFunc(svr.ctx, func() {
		_ = conn.Close()
		_ = backend.Close()
	})
	defer stop()
	libio.Join(conn, backend)
}

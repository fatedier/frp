// Copyright 2019 fatedier, fatedier@gmail.com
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
	"crypto/tls"
	"fmt"
	"net"
	"time"

	libnet "github.com/fatedier/golib/net"
)

var FRPTLSHeadByte = 0x17

// CheckAndEnableTLSServerConnWithTimeout shares a positive timeout between
// reading the first byte and completing the TLS handshake. The caller closes c on error.
func CheckAndEnableTLSServerConnWithTimeout(
	c net.Conn, tlsConfig *tls.Config, tlsOnly bool, timeout time.Duration,
) (out net.Conn, isTLS bool, custom bool, err error) {
	sc, r := libnet.NewSharedConnSize(c, 2)
	buf := make([]byte, 1)
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		_ = c.SetReadDeadline(deadline)
	}
	n, err := r.Read(buf)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, false, false, err
	}

	switch {
	case n == 1 && int(buf[0]) == FRPTLSHeadByte:
		custom = true
	case n == 1 && int(buf[0]) == 0x16:
		c = sc
	default:
		if tlsOnly {
			return nil, false, false, fmt.Errorf("non-TLS connection received on a TlsOnly server")
		}
		return sc, false, false, nil
	}

	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		// WebSocket Close waits for in-flight writes and sends a close frame.
		_ = c.SetWriteDeadline(deadline)
	}
	tlsConn := tls.Server(c, tlsConfig)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = c.SetWriteDeadline(time.Now())
		return nil, true, custom, err
	}
	if timeout > 0 {
		_ = c.SetWriteDeadline(time.Time{})
	}
	return tlsConn, true, custom, nil
}

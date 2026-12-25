// Copyright 2025 The frp Authors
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
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"github.com/fatedier/golib/pool"
	"github.com/songgao/water/waterutil"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/util/log"
	"github.com/fatedier/frp/pkg/util/xlog"
)

const (
	maxPacketSize = 1420
)

type Controller struct {
	addr string

	stopOnce sync.Once
	stopErr  error

	tun          io.ReadWriteCloser
	clientRouter *clientRouter // Route based on destination IP (client mode)
	serverRouter *serverRouter // Route based on source IP (server mode)
}

func NewController(cfg v1.VirtualNetConfig) *Controller {
	return &Controller{
		addr:         cfg.Address,
		clientRouter: newClientRouter(),
		serverRouter: newServerRouter(),
	}
}

func (c *Controller) Init() error {
	tunDevice, err := OpenTun(context.Background(), c.addr)
	if err != nil {
		return err
	}
	c.tun = tunDevice
	return nil
}

func (c *Controller) Run() error {
	conn := c.tun

	for {
		buf := pool.GetBuf(maxPacketSize)
		n, err := conn.Read(buf)
		if err != nil {
			pool.PutBuf(buf)
			log.Warnf("vnet read from tun error: %v", err)
			return err
		}

		if !c.handlePacket(buf[:n]) {
			pool.PutBuf(buf)
		}
	}
}

// handlePacket returns true if a peer took ownership of buf.
func (c *Controller) handlePacket(buf []byte) bool {
	trace := log.IsLevelEnabled(log.TraceLevel)
	if trace {
		log.Tracef("vnet read from tun [%d]: %s", len(buf), base64.StdEncoding.EncodeToString(buf))
	}

	src, dst, ok := extractIPAddrs(buf)
	if trace || !ok {
		logIPHeader(xlog.New(), buf, trace)
	}
	if !ok {
		return false
	}
	if sender, found := c.clientRouter.findConn(dst); found {
		return sender.enqueue(buf)
	}
	if sender, found := c.serverRouter.findConnBySrc(dst); found {
		return sender.enqueue(buf)
	}
	if trace {
		log.Tracef("no route found for packet from %s to %s", src, dst)
	}
	return false
}

func (c *Controller) Stop() error {
	c.stopOnce.Do(func() {
		if c.tun != nil {
			c.stopErr = c.tun.Close()
		}
		if c.clientRouter != nil {
			c.clientRouter.stop()
		}
		if c.serverRouter != nil {
			c.serverRouter.stop()
		}
	})
	return c.stopErr
}

// Match the length checks in x/net's ipv4.Header.Parse and ipv6.ParseHeader.
// Malformed packets still go through the parser for the original error message.
func validIPHeaderLength(data []byte) bool {
	if len(data) < ipv4.HeaderLen {
		return false
	}
	if waterutil.IsIPv4(data) {
		headerLen := int(data[0]&0x0f) << 2
		return headerLen >= ipv4.HeaderLen && len(data) >= headerLen
	}
	return waterutil.IsIPv6(data) && len(data) >= ipv6.HeaderLen
}

func extractIPAddrs(data []byte) (src, dst netip.Addr, ok bool) {
	if !validIPHeaderLength(data) {
		return src, dst, false
	}
	if waterutil.IsIPv4(data) {
		return netip.AddrFrom4([4]byte(data[12:16])), netip.AddrFrom4([4]byte(data[16:20])), true
	}
	return netip.AddrFrom16([16]byte(data[8:24])), netip.AddrFrom16([16]byte(data[24:40])), true
}

// Only parse full headers for trace output and parser-specific warnings.
func logIPHeader(xl *xlog.Logger, data []byte, trace bool) {
	switch {
	case len(data) == 0:
		return
	case waterutil.IsIPv4(data):
		header, err := ipv4.ParseHeader(data)
		if err != nil {
			xl.Warnf("parse ipv4 header error: %v", err)
		} else if trace {
			xl.Tracef("%s >> %s %d/%-4d %-4x %d",
				header.Src, header.Dst,
				header.Len, header.TotalLen, header.ID, header.Flags)
		}
	case waterutil.IsIPv6(data):
		header, err := ipv6.ParseHeader(data)
		if err != nil {
			xl.Warnf("parse ipv6 header error: %v", err)
		} else if trace {
			xl.Tracef("%s >> %s %d %d",
				header.Src, header.Dst,
				header.PayloadLen, header.TrafficClass)
		}
	case trace:
		xl.Tracef("unknown packet, discarded(%d)", len(data))
	}
}

func (c *Controller) readLoopClient(ctx context.Context, conn io.ReadWriteCloser) {
	defer c.clientRouter.removeConnRoute(conn)
	c.readLoop(ctx, conn, nil)
}

func (c *Controller) readLoopServer(ctx context.Context, conn io.ReadWriteCloser, onClose func()) {
	if onClose != nil {
		defer onClose()
	}
	sender := c.serverRouter.addConn(conn)
	if sender == nil {
		return
	}
	defer c.serverRouter.cleanupConnIPs(sender)
	c.readLoop(ctx, conn, sender)
}

func (c *Controller) readLoop(ctx context.Context, conn io.Reader, server *peerSender) {
	xl := xlog.FromContextSafe(ctx)
	side := "client"
	if server != nil {
		side = "server"
	}

	var header [4]byte
	buf := make([]byte, maxPacketSize)
	for {
		data, err := readMessage(conn, &header, buf)
		if err != nil {
			xl.Warnf("%s read error: %v", side, err)
			return
		}

		trace := xl.IsTraceEnabled()
		src, _, ok := extractIPAddrs(data)
		if trace || !ok {
			logIPHeader(xl, data, trace)
		}
		if !ok {
			continue
		}
		if server != nil {
			c.serverRouter.registerSrcIP(src, server)
		}

		if trace {
			xl.Tracef("vnet write to tun (%s) [%d]: %s", side, len(data), base64.StdEncoding.EncodeToString(data))
		}
		if _, err := c.tun.Write(data); err != nil {
			xl.Warnf("%s write tun error: %v", side, err)
		}
	}
}

// RegisterClientRoute registers a client route (based on destination IP CIDR)
// and starts the read loop
func (c *Controller) RegisterClientRoute(ctx context.Context, name string, routes []net.IPNet, conn io.ReadWriteCloser) {
	if c.clientRouter.addRoute(name, routes, conn) {
		go c.readLoopClient(ctx, conn)
	}
}

// UnregisterClientRoute removes a client route only when it is still owned by conn.
func (c *Controller) UnregisterClientRoute(name string, conn io.Writer) bool {
	return c.clientRouter.delRoute(name, conn)
}

// StartServerConnReadLoop starts the read loop for a server connection
// (dynamically associates with source IPs)
func (c *Controller) StartServerConnReadLoop(ctx context.Context, conn io.ReadWriteCloser, onClose func()) {
	go c.readLoopServer(ctx, conn, onClose)
}

// ParseRoutes Convert route strings to IPNet objects
func ParseRoutes(routeStrings []string) ([]net.IPNet, error) {
	routes := make([]net.IPNet, 0, len(routeStrings))
	for _, r := range routeStrings {
		_, ipNet, err := net.ParseCIDR(r)
		if err != nil {
			return nil, fmt.Errorf("parse route %s error: %v", r, err)
		}
		routes = append(routes, *ipNet)
	}
	return routes, nil
}

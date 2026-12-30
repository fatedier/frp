// Copyright 2023 The frp Authors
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

package ssh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"
	"golang.org/x/crypto/ssh"

	"github.com/fatedier/frp/client/proxy"
	"github.com/fatedier/frp/pkg/config"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/pkg/util/xlog"
	"github.com/fatedier/frp/pkg/virtual"
)

const (
	// https://datatracker.ietf.org/doc/html/rfc4254#page-16
	ChannelTypeServerOpenChannel = "forwarded-tcpip"
	RequestTypeForward           = "tcpip-forward"
)

type tcpipForward struct {
	Host string
	Port uint32
}

// https://datatracker.ietf.org/doc/html/rfc4254#section-6.5
type execPayload struct {
	Command string
}

// https://datatracker.ietf.org/doc/html/rfc4254#page-16
type forwardedTCPPayload struct {
	Addr string
	Port uint32

	OriginAddr string
	OriginPort uint32
}

type TunnelServer struct {
	underlyingConn net.Conn
	sshConn        *ssh.ServerConn
	sc             *ssh.ServerConfig
	firstChannel   ssh.Channel
	firstChannelMu sync.Mutex

	vc                 *virtual.Client
	peerServerListener *netpkg.InternalListener
	doneCh             chan struct{}
	closeDoneChOnce    sync.Once
	wg                 sync.WaitGroup
}

// tunnelServerError distinguishes local setup failures from client input and disconnects.
type tunnelServerError struct{ error }

func (e tunnelServerError) Unwrap() error { return e.error }

func NewTunnelServer(conn net.Conn, sc *ssh.ServerConfig, peerServerListener *netpkg.InternalListener) (*TunnelServer, error) {
	s := &TunnelServer{
		underlyingConn:     conn,
		sc:                 sc,
		peerServerListener: peerServerListener,
		doneCh:             make(chan struct{}),
	}
	return s, nil
}

func (s *TunnelServer) closeConn() {
	s.closeDoneChOnce.Do(func() {
		if s.sshConn != nil {
			_ = s.sshConn.Close()
		}
		if s.doneCh != nil {
			close(s.doneCh)
		}
	})
}

func (s *TunnelServer) Run() error {
	return s.RunContext(context.Background())
}

func (s *TunnelServer) RunContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stopClose := context.AfterFunc(ctx, func() {
		if s.underlyingConn != nil {
			_ = s.underlyingConn.Close()
		}
	})
	defer stopClose()

	sshConn, channels, requests, err := ssh.NewServerConn(s.underlyingConn, s.sc)
	if err != nil {
		return err
	}

	s.sshConn = sshConn
	defer s.wg.Wait()
	defer s.closeConn()

	addr, extraPayload, err := s.waitForwardAddrAndExtraPayload(ctx, channels, requests, 3*time.Second)
	if err != nil {
		return err
	}

	clientCfg, pc, helpMessage, err := s.parseClientAndProxyConfigurer(addr, extraPayload)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			s.writeToClient(helpMessage)
			return nil
		}
		s.writeToClient(err.Error())
		return fmt.Errorf("parse flags from ssh client error: %w", err)
	}
	if err := clientCfg.Complete(); err != nil {
		s.writeToClient(fmt.Sprintf("failed to complete client config: %v", err))
		return fmt.Errorf("complete client config error: %v", err)
	}
	if sshConn.Permissions != nil {
		clientCfg.User = util.EmptyOr(sshConn.Permissions.Extensions["user"], clientCfg.User)
	}
	pc.Complete()

	vc, err := virtual.NewClient(virtual.ClientOptions{
		Common: clientCfg,
		Spec: &msg.ClientSpec{
			Type: "ssh-tunnel",
			// If ssh does not require authentication, then the virtual client needs to authenticate through a token.
			// Otherwise, once ssh authentication is passed, the virtual client does not need to authenticate again.
			AlwaysAuthPass: !s.sc.NoClientAuth,
		},
		HandleWorkConnCb: func(base *v1.ProxyBaseConfig, workConn net.Conn, m *msg.StartWorkConn) bool {
			// join workConn and ssh channel
			c, err := s.openConn(addr)
			if err != nil {
				log.Tracef("open conn error: %v", err)
				workConn.Close()
				return false
			}
			netpkg.Join(c, workConn)
			return false
		},
	})
	if err != nil {
		return tunnelServerError{err}
	}
	s.vc = vc
	defer s.vc.Close()

	// transfer connection from virtual client to server peer listener
	s.wg.Go(func() {
		l := s.vc.PeerListener()
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if s.peerServerListener == nil || s.peerServerListener.PutConn(conn) != nil {
				_ = conn.Close()
			}
		}
	})
	xl := xlog.New().AddPrefix(xlog.LogPrefix{Name: "sshVirtualClient", Value: "sshVirtualClient", Priority: 100})
	vcCtx := xlog.NewContext(ctx, xl)
	s.wg.Go(func() {
		vcErr := s.vc.Run(vcCtx)
		if vcErr != nil && ctx.Err() == nil {
			s.writeToClient(vcErr.Error())
		}

		// If vc.Run returns, it means that the virtual client has been closed, and the ssh tunnel connection should be closed.
		// One scenario is that the virtual client exits due to login failure.
		s.closeConn()
	})

	s.vc.UpdateProxyConfigurer([]v1.ProxyConfigurer{pc})

	if ps, err := s.waitProxyStatusReady(ctx, pc.GetBaseConfig().Name, time.Second); err != nil {
		if ctx.Err() == nil {
			s.writeToClient(err.Error())
			log.Warnf("wait proxy status ready error: %v", err)
		}
	} else {
		// success
		s.writeToClient(createSuccessInfo(clientCfg.User, pc, ps))
		_ = sshConn.Wait()
	}

	log.Tracef("ssh tunnel connection from %v closed", sshConn.RemoteAddr())
	return nil
}

func (s *TunnelServer) writeToClient(data string) {
	s.firstChannelMu.Lock()
	defer s.firstChannelMu.Unlock()
	if s.firstChannel == nil {
		return
	}
	_, _ = s.firstChannel.Write([]byte(data + "\n"))
}

func (s *TunnelServer) waitForwardAddrAndExtraPayload(
	ctx context.Context,
	channels <-chan ssh.NewChannel,
	requests <-chan *ssh.Request,
	timeout time.Duration,
) (*tcpipForward, string, error) {
	addrCh := make(chan *tcpipForward, 1)
	extraPayloadCh := make(chan string, 1)

	// get forward address
	s.wg.Go(func() {
		addrGot := false
		for req := range requests {
			if req.Type == RequestTypeForward && !addrGot {
				payload := tcpipForward{}
				if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
					continue
				}
				addrGot = true
				addrCh <- &payload
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	})

	// get extra payload
	s.wg.Go(func() {
		for newChannel := range channels {
			// extraPayload will send to extraPayloadCh
			s.wg.Go(func() {
				s.handleNewChannel(newChannel, extraPayloadCh)
			})
		}
	})

	var (
		addr         *tcpipForward
		extraPayload string
		ctxDone      <-chan struct{}
	)
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case v := <-addrCh:
			addr = v
		case extra := <-extraPayloadCh:
			extraPayload = extra
		case <-ctxDone:
			return nil, "", ctx.Err()
		case <-timer.C:
			return nil, "", fmt.Errorf("get addr and extra payload timeout")
		}
		if addr != nil && extraPayload != "" {
			break
		}
	}
	return addr, extraPayload, nil
}

func (s *TunnelServer) parseClientAndProxyConfigurer(_ *tcpipForward, extraPayload string) (*v1.ClientCommonConfig, v1.ProxyConfigurer, string, error) {
	helpMessage := ""
	cmd := &cobra.Command{
		Use:   "ssh v0@{address} [command]",
		Short: "ssh v0@{address} [command]",
		Run:   func(*cobra.Command, []string) {},
	}
	cmd.SetGlobalNormalizationFunc(config.WordSepNormalizeFunc)

	args := strings.Split(extraPayload, " ")
	if len(args) < 1 {
		return nil, nil, helpMessage, fmt.Errorf("invalid extra payload")
	}
	proxyType := strings.TrimSpace(args[0])
	supportTypes := []string{"tcp", "http", "https", "tcpmux", "stcp"}
	if !slices.Contains(supportTypes, proxyType) {
		return nil, nil, helpMessage, fmt.Errorf("invalid proxy type: %s, support types: %v", proxyType, supportTypes)
	}
	pc := v1.NewProxyConfigurerByType(v1.ProxyType(proxyType))
	if pc == nil {
		return nil, nil, helpMessage, tunnelServerError{errors.New("new proxy configurer error")}
	}
	config.RegisterProxyFlags(cmd, pc, config.WithSSHMode())

	clientCfg := v1.ClientCommonConfig{}
	config.RegisterClientCommonConfigFlags(cmd, &clientCfg, config.WithSSHMode())

	cmd.InitDefaultHelpCmd()
	if err := cmd.ParseFlags(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			helpMessage = cmd.UsageString()
		}
		return nil, nil, helpMessage, err
	}
	// if name is not set, generate a random one
	if pc.GetBaseConfig().Name == "" {
		id, err := util.RandIDWithLen(8)
		if err != nil {
			return nil, nil, helpMessage, tunnelServerError{fmt.Errorf("generate random id error: %w", err)}
		}
		pc.GetBaseConfig().Name = fmt.Sprintf("sshtunnel-%s-%s", proxyType, id)
	}
	return &clientCfg, pc, helpMessage, nil
}

func (s *TunnelServer) handleNewChannel(channel ssh.NewChannel, extraPayloadCh chan string) {
	ch, reqs, err := channel.Accept()
	if err != nil {
		return
	}
	s.firstChannelMu.Lock()
	if s.firstChannel == nil {
		s.firstChannel = ch
	}
	s.firstChannelMu.Unlock()
	s.wg.Go(func() {
		s.keepAlive(ch)
	})

	for req := range reqs {
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		if req.Type != "exec" {
			continue
		}
		extraPayload, ok := parseExecPayload(req.Payload)
		if !ok {
			continue
		}
		select {
		case extraPayloadCh <- extraPayload:
		default:
		}
	}
}

func parseExecPayload(payload []byte) (string, bool) {
	var msg execPayload
	if err := ssh.Unmarshal(payload, &msg); err != nil {
		return "", false
	}
	return msg.Command, true
}

func (s *TunnelServer) keepAlive(ch ssh.Channel) {
	tk := time.NewTicker(time.Second * 30)
	defer tk.Stop()

	for {
		select {
		case <-tk.C:
			_, err := ch.SendRequest("heartbeat", false, nil)
			if err != nil {
				return
			}
		case <-s.doneCh:
			return
		}
	}
}

func (s *TunnelServer) openConn(addr *tcpipForward) (net.Conn, error) {
	payload := forwardedTCPPayload{
		Addr: addr.Host,
		Port: addr.Port,
		// Note: Here is just for compatibility, not the real source address.
		OriginAddr: addr.Host,
		OriginPort: addr.Port,
	}
	channel, reqs, err := s.sshConn.OpenChannel(ChannelTypeServerOpenChannel, ssh.Marshal(&payload))
	if err != nil {
		return nil, fmt.Errorf("open ssh channel error: %v", err)
	}
	go ssh.DiscardRequests(reqs)

	return newSSHChannelConn(channel, s.underlyingConn), nil
}

// sshChannelConn adapts a single multiplexed ssh.Channel to net.Conn using
// underlying only for addresses and deadlines. It intentionally does not
// implement NetConn() so aborting one channel never affects the shared SSH
// transport connection.
type sshChannelConn struct {
	ssh.Channel
	underlying net.Conn
}

func newSSHChannelConn(channel ssh.Channel, underlying net.Conn) *sshChannelConn {
	return &sshChannelConn{
		Channel:    channel,
		underlying: underlying,
	}
}

func (c *sshChannelConn) LocalAddr() net.Addr {
	if c.underlying != nil {
		return c.underlying.LocalAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (c *sshChannelConn) RemoteAddr() net.Addr {
	if c.underlying != nil {
		return c.underlying.RemoteAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (c *sshChannelConn) SetDeadline(t time.Time) error {
	if c.underlying != nil {
		return c.underlying.SetDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "ssh", Err: errors.New("deadline not supported")}
}

func (c *sshChannelConn) SetReadDeadline(t time.Time) error {
	if c.underlying != nil {
		return c.underlying.SetReadDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "ssh", Err: errors.New("deadline not supported")}
}

func (c *sshChannelConn) SetWriteDeadline(t time.Time) error {
	if c.underlying != nil {
		return c.underlying.SetWriteDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "ssh", Err: errors.New("deadline not supported")}
}

func (s *TunnelServer) waitProxyStatusReady(ctx context.Context, name string, timeout time.Duration) (*proxy.WorkingStatus, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	statusExporter := s.vc.Service().StatusExporter()

	for {
		select {
		case <-ticker.C:
			ps, ok := statusExporter.GetProxyStatus(name)
			if !ok {
				continue
			}
			switch ps.Phase {
			case proxy.ProxyPhaseRunning:
				return ps, nil
			case proxy.ProxyPhaseStartErr, proxy.ProxyPhaseClosed:
				return ps, errors.New(ps.Err)
			}
		case <-ctxDone:
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("wait proxy status ready timeout")
		case <-s.doneCh:
			return nil, fmt.Errorf("ssh tunnel server closed")
		}
	}
}

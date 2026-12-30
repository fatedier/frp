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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

type Gateway struct {
	ctx    context.Context
	cancel context.CancelFunc

	bindPort int
	ln       net.Listener

	peerServerListener *netpkg.InternalListener

	sshConfig *ssh.ServerConfig
}

func NewGateway(
	cfg v1.SSHTunnelGateway, bindAddr string,
	peerServerListener *netpkg.InternalListener,
) (*Gateway, error) {
	sshConfig := &ssh.ServerConfig{}

	// privateKey
	var (
		privateKeyBytes []byte
		err             error
	)
	if cfg.PrivateKeyFile != "" {
		privateKeyBytes, err = os.ReadFile(cfg.PrivateKeyFile)
	} else {
		if cfg.AutoGenPrivateKeyPath != "" {
			privateKeyBytes, _ = os.ReadFile(cfg.AutoGenPrivateKeyPath)
		}
		if len(privateKeyBytes) == 0 {
			privateKeyBytes, err = transport.NewRandomPrivateKey()
			if err == nil && cfg.AutoGenPrivateKeyPath != "" {
				err = os.WriteFile(cfg.AutoGenPrivateKeyPath, privateKeyBytes, 0o600)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	privateKey, err := ssh.ParsePrivateKey(privateKeyBytes)
	if err != nil {
		return nil, err
	}
	sshConfig.AddHostKey(privateKey)

	sshConfig.NoClientAuth = cfg.AuthorizedKeysFile == ""
	if cfg.AuthorizedKeysFile != "" {
		cache := &authorizedKeysCache{
			path: cfg.AuthorizedKeysFile,
			now:  time.Now,
			open: os.Open,
			read: io.ReadAll,
		}
		sshConfig.PublicKeyCallback = cache.publicKeyCallback
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(bindAddr, strconv.Itoa(cfg.BindPort)))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Gateway{
		ctx:                ctx,
		cancel:             cancel,
		bindPort:           cfg.BindPort,
		ln:                 ln,
		peerServerListener: peerServerListener,
		sshConfig:          sshConfig,
	}, nil
}

func (g *Gateway) Run() {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := netpkg.AcceptWithRetry(g.ln, nil)
		if err != nil {
			return
		}
		wg.Go(func() {
			g.handleConn(conn)
		})
	}
}

func (g *Gateway) Close() error {
	if g.cancel != nil {
		g.cancel()
	}
	return g.ln.Close()
}

func (g *Gateway) handleConn(conn net.Conn) {
	defer conn.Close()

	ts, err := NewTunnelServer(conn, g.sshConfig, g.peerServerListener)
	if err != nil {
		return
	}
	if err := ts.RunContext(g.ctx); err != nil {
		if _, ok := errors.AsType[tunnelServerError](err); ok {
			log.Errorf("ssh tunnel server run error: %v", err)
		} else {
			log.Debugf("ssh tunnel server run error: %v", err)
		}
	}
}

// Filesystems with coarse timestamps can hide same-size writes within this window.
const authorizedKeysStabilityWindow = 2 * time.Second

type authorizedKeysCache struct {
	path string
	now  func() time.Time
	open func(string) (*os.File, error)
	read func(io.Reader) ([]byte, error)

	mu   sync.Mutex
	info os.FileInfo
	keys map[string]string // Immutable once published to callers.
}

func (c *authorizedKeysCache) publicKeyCallback(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	keys, err := c.load()
	if err != nil {
		log.Errorf("load authorized keys file error: %v", err)
		return nil, fmt.Errorf("internal error")
	}

	user, ok := keys[string(key.Marshal())]
	if !ok {
		return nil, fmt.Errorf("unknown public key for remoteAddr %q", conn.RemoteAddr())
	}
	return &ssh.Permissions{
		Extensions: map[string]string{"user": user},
	}, nil
}

func (c *authorizedKeysCache) load() (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	// Recheck read access even on cache hits. Permissions can change independently of mtime.
	f, err := c.open(c.path)
	if err != nil {
		c.info, c.keys = nil, nil
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	stable := err == nil && now.Sub(info.ModTime()) >= authorizedKeysStabilityWindow
	if stable && c.info != nil && os.SameFile(c.info, info) && c.info.Mode() == info.Mode() &&
		c.info.ModTime().Equal(info.ModTime()) && c.info.Size() == info.Size() {
		return c.keys, nil
	}

	c.info, c.keys = nil, nil
	if err != nil {
		return nil, err
	}
	data, err := c.read(f)
	if err != nil {
		return nil, err
	}
	keys, err := parseAuthorizedKeys(data)
	if err != nil {
		return nil, err
	}
	if stable {
		c.info, c.keys = info, keys
	}
	return keys, nil
}

func parseAuthorizedKeys(data []byte) (map[string]string, error) {
	keys := make(map[string]string)
	for len(data) > 0 {
		pubKey, comment, _, rest, err := ssh.ParseAuthorizedKey(data)
		if err != nil {
			return nil, err
		}

		keys[string(pubKey.Marshal())] = strings.TrimSpace(comment)
		data = skipBlankAndCommentLines(rest)
	}
	return keys, nil
}

// skipBlankAndCommentLines drops leading blank lines and comments.
// ssh.ParseAuthorizedKey skips them as well, but returns an error if no key follows.
func skipBlankAndCommentLines(data []byte) []byte {
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		line = bytes.Trim(bytes.TrimSuffix(line, []byte("\r")), " \t")
		if len(line) > 0 && line[0] != '#' {
			break
		}
		data = rest
	}
	return data
}

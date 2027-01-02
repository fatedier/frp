// Copyright 2027 The frp Authors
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

package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/fatedier/frp/pkg/util/log"
)

const serverTLSReloadInterval = 10 * time.Second

// ServerTLSReloader serves a NewServerTLSConfig config and keeps it up to date with its files.
type ServerTLSReloader struct {
	certPath, keyPath, caPath string

	current atomic.Pointer[tls.Config]
	// contents are the file contents current was loaded from.
	contents [][]byte
}

func NewServerTLSReloader(certPath, keyPath, caPath string) (*ServerTLSReloader, error) {
	r := &ServerTLSReloader{certPath: certPath, keyPath: keyPath, caPath: caPath}
	if _, err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// Config returns a server config that uses the latest loaded files for each new handshake.
func (r *ServerTLSReloader) Config(nextProtos ...string) *tls.Config {
	latest := func(*tls.ClientHelloInfo) (*tls.Config, error) {
		cfg := r.current.Load().Clone()
		cfg.NextProtos = nextProtos
		return cfg, nil
	}
	cfg, _ := latest(nil)
	cfg.GetConfigForClient = latest
	return cfg
}

// Run checks the files for changes until ctx is done. If they cannot be loaded,
// the previous ones stay in use and loading is retried on the next check.
func (r *ServerTLSReloader) Run(ctx context.Context) {
	ticker := time.NewTicker(serverTLSReloadInterval)
	defer ticker.Stop()

	lastErr := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		changed, err := r.reload()
		switch {
		case err != nil:
			// Log a persistent error once instead of on every check.
			if err.Error() != lastErr {
				log.Warnf("reload TLS files error, keep using the previous ones: %v", err)
			}
			lastErr = err.Error()
			continue
		case changed:
			log.Infof("TLS files reloaded, certFile [%s], trustedCaFile [%s]", r.certPath, r.caPath)
		}
		lastErr = ""
	}
}

func (r *ServerTLSReloader) reload() (changed bool, err error) {
	var paths []string
	if r.certPath != "" && r.keyPath != "" {
		paths = append(paths, r.certPath, r.keyPath)
	}
	if r.caPath != "" {
		paths = append(paths, r.caPath)
	}
	contents := make([][]byte, 0, len(paths))
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		contents = append(contents, content)
	}
	if r.current.Load() != nil && slices.EqualFunc(contents, r.contents, bytes.Equal) {
		return false, nil
	}

	// The files are read again here. If they changed in between, the next check reloads them.
	cfg, err := NewServerTLSConfig(r.certPath, r.keyPath, r.caPath)
	if err != nil {
		return false, err
	}
	r.contents = contents
	r.current.Store(cfg)
	return true, nil
}

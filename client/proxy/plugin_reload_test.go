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

//go:build !frps

package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
	"github.com/fatedier/frp/pkg/util/xlog"
)

type reloadError struct {
	err error
}

type testReloadPlugin struct {
	calls  atomic.Int32
	state  atomic.Pointer[reloadError]
	reload func() error
}

func (p *testReloadPlugin) Name() string                                   { return "test" }
func (p *testReloadPlugin) Handle(context.Context, *plugin.ConnectionInfo) {}
func (p *testReloadPlugin) Close() error                                   { return nil }

func (p *testReloadPlugin) Reload() error {
	p.calls.Add(1)
	err := p.reload()
	p.state.Store(&reloadError{err: err})
	return err
}

func (p *testReloadPlugin) ReloadError() error {
	if s := p.state.Load(); s != nil {
		return s.err
	}
	return nil
}

func reloadFixture(p *testReloadPlugin) (*Manager, *Wrapper, *BaseProxy) {
	base := &BaseProxy{proxyPlugin: p}
	pw := &Wrapper{
		WorkingStatus: WorkingStatus{Name: "same", Phase: ProxyPhaseRunning},
		pxy:           &GeneralTCPProxy{BaseProxy: base},
		xl:            xlog.New(),
	}
	return &Manager{proxies: map[string]*Wrapper{"same": pw}}, pw, base
}

func TestPluginSnapshotSkipsReplacedAndStopped(t *testing.T) {
	p := &testReloadPlugin{reload: func() error { return nil }}
	pm, pw, base := reloadFixture(p)
	run := pm.PreparePluginReload()
	q := &testReloadPlugin{reload: func() error { return nil }}
	pw.mu.Lock()
	base.proxyPlugin = q
	pw.mu.Unlock()
	run()
	require.Zero(t, p.calls.Load())
	require.Zero(t, q.calls.Load())
	run = pm.PreparePluginReload()
	pw.mu.Lock()
	pw.Phase = ProxyPhaseClosed
	pw.mu.Unlock()
	run()
	require.Zero(t, q.calls.Load())
}

func TestPluginErrorOwnershipAndLockIsolation(t *testing.T) {
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p := &testReloadPlugin{reload: func() error {
		close(started)
		<-release
		return errors.New("bad certificate")
	}}
	pm, pw, base := reloadFixture(p)
	other := &testReloadPlugin{reload: func() error { return nil }}
	pm2, _, _ := reloadFixture(other)
	run := pm.PreparePluginReload()
	releaseReload := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		releaseReload()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("reload did not finish")
		}
	})
	go func() {
		run()
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("not started")
	}
	require.True(t, pm.mu.TryLock())
	pm.mu.Unlock()
	require.True(t, pw.mu.TryLock())
	pw.mu.Unlock()
	require.Empty(t, pw.GetStatus().Err)
	require.Zero(t, other.calls.Load(), "same name in another manager must be isolated")
	pm2.PreparePluginReload()()
	require.EqualValues(t, 1, other.calls.Load())
	q := &testReloadPlugin{reload: func() error { return nil }}
	pw.mu.Lock()
	base.proxyPlugin = q
	pw.mu.Unlock()
	releaseReload()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("not done")
	}
	require.Error(t, p.ReloadError())
	require.Empty(t, pw.GetStatus().Err, "retired plugin errors must not attach to its replacement")
	q.state.Store(&reloadError{err: errors.New("new plugin error")})
	require.Contains(t, pw.GetStatus().Err, "new plugin error")
	require.Empty(t, pw.Err, "plugin state must not overwrite lifecycle errors")
	pw.mu.Lock()
	pw.Err = "lifecycle"
	pw.mu.Unlock()
	require.Contains(t, pw.GetStatus().Err, "lifecycle; reload plugin")
	require.NoError(t, q.Reload())
	require.Equal(t, "lifecycle", pw.GetStatus().Err)
}

func testSelfSignedCertPEM(t *testing.T, serial int64) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func handshakeCertSerial(t *testing.T, pw *Wrapper) int64 {
	t.Helper()
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()
	require.NoError(t, clientRaw.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, serverRaw.SetDeadline(time.Now().Add(5*time.Second)))

	pw.InWorkConn(serverRaw, &msg.StartWorkConn{ProxyName: pw.Name})

	tlsConn := tls.Client(clientRaw, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "localhost",
	})
	defer tlsConn.Close()
	require.NoError(t, tlsConn.Handshake())
	certs := tlsConn.ConnectionState().PeerCertificates
	require.NotEmpty(t, certs)
	return certs[0].SerialNumber.Int64()
}

func TestPluginReloadDuringCheckFailed(t *testing.T) {
	t.Run("reloads live plugin in CheckFailed and skips Closed", func(t *testing.T) {
		p := &testReloadPlugin{reload: func() error { return nil }}
		pm, pw, _ := reloadFixture(p)
		pw.mu.Lock()
		pw.Phase = ProxyPhaseCheckFailed
		pw.mu.Unlock()

		pm.PreparePluginReload()()
		require.EqualValues(t, 1, p.calls.Load())

		pw.mu.Lock()
		pw.Phase = ProxyPhaseClosed
		pw.mu.Unlock()

		pm.PreparePluginReload()()
		require.EqualValues(t, 1, p.calls.Load())
	})

	t.Run("https2http serves rotated certificate after CheckFailed recovery", func(t *testing.T) {
		dir := t.TempDir()
		crtPath := filepath.Join(dir, "tls.crt")
		keyPath := filepath.Join(dir, "tls.key")

		cert1, key1 := testSelfSignedCertPEM(t, 1)
		require.NoError(t, os.WriteFile(crtPath, cert1, 0o600))
		require.NoError(t, os.WriteFile(keyPath, key1, 0o600))

		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.Complete()
		proxyCfg := newHealthCheckPluginProxyConfig("https2http-hc", 18085, v1.TypedClientPluginOptions{
			Type: v1.PluginHTTPS2HTTP,
			ClientPluginOptions: &v1.HTTPS2HTTPPluginOptions{
				Type:      v1.PluginHTTPS2HTTP,
				LocalAddr: "127.0.0.1:1",
				CrtPath:   crtPath,
				KeyPath:   keyPath,
			},
		})

		ctx := xlog.NewContext(t.Context(), xlog.New())
		pw := NewWrapper(ctx, proxyCfg, clientCfg, nil, func(any) error { return nil }, nil, nil, "")
		pm := &Manager{proxies: map[string]*Wrapper{proxyCfg.Name: pw}}
		defer pm.Close()

		pw.mu.Lock()
		pw.Phase = ProxyPhaseWaitStart
		pw.mu.Unlock()
		require.NoError(t, pw.SetRunningStatus("127.0.0.1:28085", ""))
		require.Equal(t, int64(1), handshakeCertSerial(t, pw))

		// Proxy enters CheckFailed while certificate is rotated and reloaded.
		pw.mu.Lock()
		pw.Phase = ProxyPhaseCheckFailed
		pw.mu.Unlock()

		cert2, key2 := testSelfSignedCertPEM(t, 2)
		require.NoError(t, os.WriteFile(crtPath, cert2, 0o600))
		require.NoError(t, os.WriteFile(keyPath, key2, 0o600))

		pm.PreparePluginReload()()

		// Recover back to Running (reusing the existing plugin instance).
		pw.mu.Lock()
		pw.Phase = ProxyPhaseWaitStart
		pw.mu.Unlock()
		require.NoError(t, pw.SetRunningStatus("127.0.0.1:28085", ""))

		require.Equal(t, int64(2), handshakeCertSerial(t, pw))
	})
}

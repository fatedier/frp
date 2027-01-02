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
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func writeCertFiles(t *testing.T, name, certPath, keyPath string) tls.Certificate {
	t.Helper()
	cert, certPEM := newSelfSignedCert(t, name)
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return cert
}

// handshake returns the client's connection state and the server's handshake error.
func handshake(t *testing.T, serverCfg, clientCfg *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	clientRaw, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer clientRaw.Close()
	serverRaw, err := ln.Accept()
	require.NoError(t, err)
	defer serverRaw.Close()
	require.NoError(t, clientRaw.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, serverRaw.SetDeadline(time.Now().Add(5*time.Second)))

	client := tls.Client(clientRaw, clientCfg)
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		if client.Handshake() == nil {
			// Read the session tickets so that the client can resume.
			_, _ = client.Read(make([]byte, 1))
		}
	}()
	server := tls.Server(serverRaw, serverCfg)
	if err := server.Handshake(); err != nil {
		return tls.ConnectionState{}, err
	}
	_, err = server.Write([]byte("x"))
	require.NoError(t, err)
	<-clientDone
	return client.ConnectionState(), nil
}

func TestServerTLSReloaderCertificate(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	original := writeCertFiles(t, "original", certPath, keyPath)
	r, err := NewServerTLSReloader(certPath, keyPath, "")
	require.NoError(t, err)

	cfg := r.Config("frp")
	checkServed := func(want tls.Certificate) {
		t.Helper()
		// frpc sends no server name when serverAddr is an IP address.
		for _, serverName := range []string{"", "frps.example.com"} {
			state, err := handshake(t, cfg, &tls.Config{ServerName: serverName, InsecureSkipVerify: true, NextProtos: []string{"frp"}})
			require.NoError(t, err)
			require.Equal(t, want.Certificate[0], state.PeerCertificates[0].Raw)
		}
	}
	checkServed(original)

	changed, err := r.reload()
	require.NoError(t, err)
	require.False(t, changed)

	renewed := writeCertFiles(t, "renewed", certPath, keyPath)
	changed, err = r.reload()
	require.NoError(t, err)
	require.True(t, changed)
	checkServed(renewed)

	// Only the certificate has been replaced so far, so it does not match the key.
	saved, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	next := writeCertFiles(t, "next", certPath, keyPath)
	nextKey, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(keyPath, saved, 0o600))
	_, err = r.reload()
	require.Error(t, err)
	checkServed(renewed)

	require.NoError(t, os.Remove(keyPath))
	_, err = r.reload()
	require.Error(t, err)
	checkServed(renewed)

	require.NoError(t, os.WriteFile(keyPath, nextKey, 0o600))
	changed, err = r.reload()
	require.NoError(t, err)
	require.True(t, changed)
	checkServed(next)
}

func TestServerTLSReloaderTrustedCA(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	oldClient, oldCA := newSelfSignedCert(t, "old")
	newClient, newCA := newSelfSignedCert(t, "new")
	require.NoError(t, os.WriteFile(caPath, oldCA, 0o600))
	r, err := NewServerTLSReloader("", "", caPath)
	require.NoError(t, err)

	cfg := r.Config()
	clientConfig := func(cert tls.Certificate) *tls.Config {
		return &tls.Config{
			ServerName:         "frps.example.com",
			InsecureSkipVerify: true,
			Certificates:       []tls.Certificate{cert},
			ClientSessionCache: tls.NewLRUClientSessionCache(1),
		}
	}
	oldClientCfg, newClientCfg := clientConfig(oldClient), clientConfig(newClient)
	_, err = handshake(t, cfg, oldClientCfg)
	require.NoError(t, err)
	// A resumed session must not let the old client in after the reload.
	state, err := handshake(t, cfg, oldClientCfg)
	require.NoError(t, err)
	require.True(t, state.DidResume)
	_, err = handshake(t, cfg, newClientCfg)
	require.Error(t, err)

	require.NoError(t, os.WriteFile(caPath, []byte("invalid"), 0o600))
	_, err = r.reload()
	require.Error(t, err)
	_, err = handshake(t, cfg, newClientCfg)
	require.Error(t, err)

	require.NoError(t, os.WriteFile(caPath, newCA, 0o600))
	changed, err := r.reload()
	require.NoError(t, err)
	require.True(t, changed)
	_, err = handshake(t, cfg, newClientCfg)
	require.NoError(t, err)
	_, err = handshake(t, cfg, oldClientCfg)
	require.Error(t, err)
	_, err = handshake(t, cfg, &tls.Config{InsecureSkipVerify: true})
	require.Error(t, err)
}

func TestServerTLSReloaderRun(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	writeCertFiles(t, "original", certPath, keyPath)
	synctest.Test(t, func(t *testing.T) {
		r, err := NewServerTLSReloader(certPath, keyPath, "")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.Run(ctx)

		require.NoError(t, os.WriteFile(certPath, []byte("invalid"), 0o600))
		time.Sleep(serverTLSReloadInterval)
		synctest.Wait()
		renewed := writeCertFiles(t, "renewed", certPath, keyPath)
		time.Sleep(serverTLSReloadInterval)
		synctest.Wait()
		require.Equal(t, renewed.Certificate, r.current.Load().Certificates[0].Certificate)
	})
}

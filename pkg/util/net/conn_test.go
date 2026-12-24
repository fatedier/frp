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

package net

import (
	"bytes"
	"io"
	stdnet "net"
	"testing"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/proto/wire"
)

func TestInternalListenerAcceptAfterClose(t *testing.T) {
	ln := NewInternalListener()
	require.NoError(t, ln.Close())
	conn, err := ln.Accept()
	require.ErrorIs(t, err, stdnet.ErrClosed)
	require.Nil(t, conn)
}

func TestEncryptionBlockCompatibility(t *testing.T) {
	key := []byte("stream-key")
	block, err := libcrypto.NewBlock(key)
	require.NoError(t, err)

	roundTrip := func(t *testing.T, a, b io.ReadWriter) {
		t.Helper()
		for _, pair := range [][2]io.ReadWriter{{a, b}, {b, a}} {
			_, err := io.WriteString(pair[0], "message")
			require.NoError(t, err)
			buf := make([]byte, len("message"))
			_, err = io.ReadFull(pair[1], buf)
			require.NoError(t, err)
			require.Equal(t, "message", string(buf))
		}
	}

	t.Run("WithEncryptionBlockConn", func(t *testing.T) {
		var buf bytes.Buffer
		raw := WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&buf, &buf, nil), nil)
		defer raw.Close()
		invalid, err := WithEncryptionBlockConn(raw, nil)
		require.Error(t, err)
		require.Nil(t, invalid)
		a, err := WithEncryptionBlockConn(raw, block)
		require.NoError(t, err)
		b, err := WithEncryptionConn(raw, key)
		require.NoError(t, err)
		roundTrip(t, a, b)
	})

	t.Run("NewCryptoReadWriterWithBlock", func(t *testing.T) {
		var buf bytes.Buffer
		invalid, err := NewCryptoReadWriterWithBlock(&buf, nil)
		require.Error(t, err)
		require.Nil(t, invalid)
		a, err := NewCryptoReadWriterWithBlock(&buf, block)
		require.NoError(t, err)
		b, err := NewCryptoReadWriter(&buf, key)
		require.NoError(t, err)
		roundTrip(t, a, b)
	})
}

func TestNewAEADCryptoReadWriterRoundTrip(t *testing.T) {
	clientConn, serverConn := stdnet.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	key := []byte("token")
	transcriptHash := bytes.Repeat([]byte{0x11}, 32)
	clientRW, err := NewAEADCryptoReadWriter(
		clientConn,
		key,
		AEADCryptoRoleClient,
		wire.AEADAlgorithmXChaCha20Poly1305,
		transcriptHash,
	)
	require.NoError(t, err)
	serverRW, err := NewAEADCryptoReadWriter(
		serverConn,
		key,
		AEADCryptoRoleServer,
		wire.AEADAlgorithmXChaCha20Poly1305,
		transcriptHash,
	)
	require.NoError(t, err)

	clientErrCh := make(chan error, 1)
	go func() {
		if _, err := clientRW.Write([]byte("ping")); err != nil {
			clientErrCh <- err
			return
		}
		buf := make([]byte, len("pong"))
		_, err := io.ReadFull(clientRW, buf)
		clientErrCh <- err
	}()

	buf := make([]byte, len("ping"))
	_, err = io.ReadFull(serverRW, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))
	_, err = serverRW.Write([]byte("pong"))
	require.NoError(t, err)
	require.NoError(t, <-clientErrCh)
}

func TestNewAEADCryptoReadWriterRejectsDifferentTranscript(t *testing.T) {
	clientConn, serverConn := stdnet.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	require.NoError(t, clientConn.SetDeadline(time.Now().Add(time.Second)))
	require.NoError(t, serverConn.SetDeadline(time.Now().Add(time.Second)))

	key := []byte("token")
	clientRW, err := NewAEADCryptoReadWriter(
		clientConn,
		key,
		AEADCryptoRoleClient,
		wire.AEADAlgorithmAES256GCM,
		bytes.Repeat([]byte{0x22}, 32),
	)
	require.NoError(t, err)
	serverRW, err := NewAEADCryptoReadWriter(
		serverConn,
		key,
		AEADCryptoRoleServer,
		wire.AEADAlgorithmAES256GCM,
		bytes.Repeat([]byte{0x33}, 32),
	)
	require.NoError(t, err)

	writeErrCh := make(chan error, 1)
	go func() {
		_, err := clientRW.Write([]byte("ping"))
		writeErrCh <- err
	}()

	buf := make([]byte, len("ping"))
	_, err = io.ReadFull(serverRW, buf)
	require.Error(t, err)
	require.NoError(t, <-writeErrCh)
}

func TestDeriveAEADControlKeysUsesDistinctDirections(t *testing.T) {
	clientToServerKey, serverToClientKey, err := deriveAEADControlKeys(
		[]byte("token"),
		wire.AEADAlgorithmXChaCha20Poly1305,
		bytes.Repeat([]byte{0x44}, 32),
	)
	require.NoError(t, err)
	require.Equal(t, []byte{
		0xa0, 0x58, 0xcd, 0x02, 0x5d, 0x96, 0x98, 0x5f,
		0xeb, 0xeb, 0xff, 0x79, 0xa1, 0x9f, 0x62, 0xb7,
		0x15, 0xe0, 0x53, 0x91, 0x3d, 0xfc, 0x74, 0x77,
		0x05, 0x91, 0x4c, 0x62, 0x4b, 0xf3, 0xd4, 0x95,
	}, clientToServerKey)
	require.NotEqual(t, clientToServerKey, serverToClientKey)
}

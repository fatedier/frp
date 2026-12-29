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

package visitor

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	libcrypto "github.com/fatedier/golib/crypto"
	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/proto/wire"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
)

func TestManagerConcurrentEncryptedNewConn(t *testing.T) {
	vm := NewManager()
	listener, err := vm.Listen("stcp", "secret", []string{"*"})
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	require.NotNil(t, vm.listeners["stcp"].encBlock)

	now := time.Now().Unix()
	signKey := util.GetAuthKey("secret", now)
	for range 4 {
		t.Run("connection", func(t *testing.T) {
			t.Parallel()
			data, err := libcrypto.Encode([]byte("visitor payload"), []byte("secret"))
			require.NoError(t, err)
			raw := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(bytes.NewReader(data), io.Discard, nil), nil)
			require.NoError(t, vm.NewConn("stcp", raw, now, signKey, true, false, "user", wire.ProtocolV1))

			// Each parallel caller can receive any of the queued streams.
			conn, err := listener.Accept()
			require.NoError(t, err)
			defer conn.Close()
			got, err := io.ReadAll(conn)
			require.NoError(t, err)
			require.Equal(t, "visitor payload", string(got))
		})
	}
}

func TestManagerNewConnCarriesWireProtocolAndUDPPacketCodec(t *testing.T) {
	vm := NewManager()
	listener, err := vm.Listen("sudp", "secret", []string{"*"})
	require.NoError(t, err)
	defer listener.Close()

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	now := time.Now().Unix()
	errCh := make(chan error, 1)
	go func() {
		errCh <- vm.NewConn(
			"sudp",
			server,
			now,
			util.GetAuthKey("secret", now),
			false,
			false,
			"user",
			wire.ProtocolV2,
			wire.UDPPacketCodecBinary,
		)
	}()

	acceptedConn, err := listener.Accept()
	require.NoError(t, err)
	defer acceptedConn.Close()

	metadata, ok := acceptedConn.(interface {
		WireProtocol() string
		UDPPacketCodec() string
	})
	require.True(t, ok)
	require.Equal(t, wire.ProtocolV2, metadata.WireProtocol())
	require.Equal(t, wire.UDPPacketCodecBinary, metadata.UDPPacketCodec())
	require.NoError(t, <-errCh)
}

func TestManagerNewConnLeavesRawConnOpenOnRejection(t *testing.T) {
	for _, state := range []string{"closed", "full"} {
		t.Run(state, func(t *testing.T) {
			vm := NewManager()
			listener, err := vm.Listen("stcp", "secret", []string{"*"})
			require.NoError(t, err)
			defer listener.Close()
			if state == "closed" {
				require.NoError(t, listener.Close())
			} else {
				filler, peer := net.Pipe()
				defer filler.Close()
				defer peer.Close()
				queued := 0
				for listener.TryPutConn(filler) == nil {
					queued++
				}
				require.Positive(t, queued)
			}

			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			now := time.Now().Unix()
			err = vm.NewConn("stcp", server, now, util.GetAuthKey("secret", now), true, true, "user", wire.ProtocolV1)
			require.Error(t, err)

			// The service sends the rejection on the original, unwrapped connection.
			require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
			resp := &msg.NewVisitorConnResp{ProxyName: "stcp", Error: err.Error()}
			done := make(chan error, 1)
			go func() { done <- msg.WriteMsg(server, resp) }()
			var got msg.NewVisitorConnResp
			require.NoError(t, msg.ReadMsgInto(client, &got))
			require.NoError(t, <-done)
			require.Equal(t, *resp, got)
		})
	}
}

func TestManagerPrepareConnCommitCancelAndClose(t *testing.T) {
	t.Run("CancelReleasesSlotAndClosesWrappedConn", func(t *testing.T) {
		vm := NewManager()
		listener, err := vm.Listen("stcp", "secret", []string{"*"})
		require.NoError(t, err)
		defer listener.Close()

		client, server := net.Pipe()
		defer client.Close()

		now := time.Now().Unix()
		prepared, err := vm.PrepareConn("stcp", server, now, util.GetAuthKey("secret", now), true, true, "user", wire.ProtocolV1)
		require.NoError(t, err)

		// Cancel releases the slot and closes the wrapped connection (unblocking client).
		prepared.Cancel()
		prepared.Cancel() // idempotent

		_, err = client.Read(make([]byte, 1))
		require.Error(t, err)

		// All listener slots remain available.
		filler, peer := net.Pipe()
		defer filler.Close()
		defer peer.Close()
		queued := 0
		for listener.TryPutConn(filler) == nil {
			queued++
		}
		require.Equal(t, 128, queued)
	})

	t.Run("CommitAfterListenerCloseClosesWrappedConn", func(t *testing.T) {
		vm := NewManager()
		listener, err := vm.Listen("stcp", "secret", []string{"*"})
		require.NoError(t, err)

		client, server := net.Pipe()
		defer client.Close()

		now := time.Now().Unix()
		prepared, err := vm.PrepareConn("stcp", server, now, util.GetAuthKey("secret", now), true, true, "user", wire.ProtocolV1)
		require.NoError(t, err)

		require.NoError(t, listener.Close())
		require.ErrorIs(t, prepared.Commit(), net.ErrClosed)

		_, err = client.Read(make([]byte, 1))
		require.Error(t, err)
	})
}

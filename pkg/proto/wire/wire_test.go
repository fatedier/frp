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

package wire

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type countingBuffer struct {
	bytes.Buffer
	writes int
}

func (b *countingBuffer) Write(p []byte) (int, error) {
	b.writes++
	return b.Buffer.Write(p)
}

func TestWriteFrameSingleWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"small", bytes.Repeat([]byte{0xa5}, 128)},
		{"medium", bytes.Repeat([]byte{0x5a}, 1472)},
		{"near limit", bytes.Repeat([]byte{0xfe}, DefaultMaxFramePayloadSize-1)},
		{"limit", bytes.Repeat([]byte{0xff}, DefaultMaxFramePayloadSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf countingBuffer
			conn := NewConn(&buf)
			want := binary.BigEndian.AppendUint32([]byte{0x12, 0x34, 0, 0}, uint32(len(tc.payload)))
			want = append(want, tc.payload...)
			require.NoError(t, conn.WriteFrame(&Frame{Type: 0x1234, Payload: tc.payload}))
			require.Equal(t, 1, buf.writes)
			require.Equal(t, want, buf.Bytes())

			got, err := conn.ReadFrame()
			require.NoError(t, err)
			require.Equal(t, &Frame{Type: 0x1234, Payload: want[8:]}, got)
		})
	}
}

func TestWriteFrameRejectsInvalidFrame(t *testing.T) {
	var buf countingBuffer
	conn := NewConn(&buf)
	require.EqualError(t, conn.WriteFrame(&Frame{Flags: 3}), "unsupported frame flags: 3")
	require.EqualError(t, conn.WriteFrame(&Frame{Payload: make([]byte, DefaultMaxFramePayloadSize+1)}),
		"frame payload length 65537 exceeds limit 65536")
	require.Zero(t, buf.writes)
}

type shortFrameWriter struct {
	io.Reader
	writes int
	err    error
}

func (w *shortFrameWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p) - 1, w.err
}

func TestWriteFrameShortWrite(t *testing.T) {
	// Preserve the writer's error, even when a short write incorrectly returns nil.
	for _, want := range []error{nil, io.ErrClosedPipe} {
		w := &shortFrameWriter{err: want}
		got := NewConn(w).WriteFrame(&Frame{Type: FrameTypeMessage, Payload: []byte("data")})
		if got != want {
			t.Fatalf("WriteFrame returned %v, want original writer error %v", got, want)
		}
		require.Equal(t, 1, w.writes)
	}
}

func TestWriteFrameWithHeadroom(t *testing.T) {
	var buf countingBuffer
	conn := NewConn(&buf)
	conn.maxFramePayloadSize = 1
	require.Error(t, conn.WriteFrameWithHeadroom(FrameTypeMessage, make([]byte, FrameHeaderSize-1)))
	require.EqualError(t, conn.WriteFrameWithHeadroom(FrameTypeMessage, make([]byte, FrameHeaderSize+2)),
		"frame payload length 2 exceeds limit 1")
	require.Zero(t, buf.writes)

	data := bytes.Repeat([]byte{0xff}, FrameHeaderSize+1)
	require.NoError(t, conn.WriteFrameWithHeadroom(FrameTypeMessage, data))
	require.Equal(t, 1, buf.writes)
	require.Equal(t, []byte{0, 16, 0, 0, 0, 0, 0, 1, 0xff}, data)
	require.Equal(t, data, buf.Bytes())
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	conn := NewConn(&buf)

	in := mustClientHello(t, BootstrapInfo{
		Transport: "tcp",
		TLS:       true,
		TCPMux:    true,
	})
	require.NoError(t, conn.WriteJSONFrame(FrameTypeClientHello, in))

	var out ClientHello
	require.NoError(t, conn.ReadJSONFrame(FrameTypeClientHello, &out))
	require.Equal(t, in, out)
}

func TestReadFrameConcurrentWriteFrame(t *testing.T) {
	var wg sync.WaitGroup
	defer wg.Wait()
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()

	const rounds = 32
	frame := func(sender, round int) *Frame {
		return &Frame{Type: uint16(round + 1), Payload: []byte{byte(sender), byte(round)}}
	}
	conns := []*Conn{NewConn(left), NewConn(right)}
	for i, conn := range conns {
		wg.Go(func() {
			for round := range rounds {
				if err := conn.WriteFrame(frame(i, round)); err != nil {
					t.Errorf("write frame: %v", err)
					left.Close()
					return
				}
			}
		})
	}
	var buf []byte
	for round := range rounds {
		got, err := conns[0].ReadFrame()
		require.NoError(t, err)
		require.Equal(t, frame(1, round), got)
		var reused Frame
		reused, buf, err = conns[1].ReadFrameInto(buf)
		require.NoError(t, err)
		require.Equal(t, frame(0, round), &reused)
	}
}

func TestReadFrameConcurrentConns(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprintf("conn-%d", i), func(t *testing.T) {
			t.Parallel()
			const rounds = 32
			data := []byte{0, byte(i + 1), 0, 0, 0, 0, 0, 1, byte(i)}
			conn := NewConn(bytes.NewBuffer(bytes.Repeat(data, rounds)))
			want := &Frame{Type: uint16(i + 1), Payload: []byte{byte(i)}}
			for range rounds {
				got, err := conn.ReadFrame()
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
}

func TestReadFrameTruncatedInput(t *testing.T) {
	var buf bytes.Buffer
	conn := NewConn(&buf)
	data := []byte{0, 16, 0, 0, 0, 0, 0, 2, 1, 2}
	for _, tc := range []struct {
		size int
		err  error
	}{
		{0, io.EOF},
		{FrameHeaderSize - 1, io.ErrUnexpectedEOF},
		{FrameHeaderSize, io.EOF},
		{FrameHeaderSize + 1, io.ErrUnexpectedEOF},
	} {
		buf.Write(data[:tc.size])
		frame, err := conn.ReadFrame()
		require.ErrorIs(t, err, tc.err)
		require.Nil(t, frame)

		buf.Write(data[:tc.size])
		got, scratch, err := conn.ReadFrameInto(nil)
		require.ErrorIs(t, err, tc.err)
		require.Zero(t, got)
		buf.Write(data)
		got, _, err = conn.ReadFrameInto(scratch)
		require.NoError(t, err)
		require.Equal(t, Frame{Type: FrameTypeMessage, Payload: []byte{1, 2}}, got)
	}
	buf.Write(data)
	frame, err := conn.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, &Frame{Type: FrameTypeMessage, Payload: []byte{1, 2}}, frame)
}

func TestReadFrameIntoReusesCapacity(t *testing.T) {
	var buf bytes.Buffer
	conn := NewConn(&buf)
	scratch := make([]byte, 0, 16)
	for _, size := range []int{8, 8192, 4, 0, 8192} {
		payload := bytes.Repeat([]byte{byte(size + 1)}, size)
		require.NoError(t, conn.WriteFrame(&Frame{Type: FrameTypeMessage, Payload: payload}))
		got, next, err := conn.ReadFrameInto(scratch)
		require.NoError(t, err)
		require.Equal(t, payload, got.Payload)
		require.Equal(t, size, cap(got.Payload))
		if size <= cap(scratch) {
			require.Same(t, &scratch[:1][0], &next[:1][0])
		}
		scratch = next
	}
}

func TestReadFrameIndependentPayloads(t *testing.T) {
	var buf bytes.Buffer
	conn := NewConn(&buf)
	for _, payload := range []string{"one", "two"} {
		require.NoError(t, conn.WriteFrame(&Frame{Type: FrameTypeMessage, Payload: []byte(payload)}))
	}
	first, err := conn.ReadFrame()
	require.NoError(t, err)
	second, err := conn.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, []byte("two"), second.Payload)
	clear(second.Payload)
	require.Equal(t, []byte("one"), first.Payload)
}

func TestReadFrameRejectsUnsupportedFlags(t *testing.T) {
	var buf bytes.Buffer
	header := make([]byte, 8)
	binary.BigEndian.PutUint16(header[0:2], FrameTypeMessage)
	binary.BigEndian.PutUint16(header[2:4], 1)
	binary.BigEndian.PutUint32(header[4:8], 0)
	buf.Write(header)

	_, err := NewConn(&buf).ReadFrame()
	require.ErrorContains(t, err, "unsupported frame flags")
}

func TestReadFrameRejectsOversizedPayload(t *testing.T) {
	var buf bytes.Buffer
	header := make([]byte, 8)
	binary.BigEndian.PutUint16(header[0:2], FrameTypeMessage)
	binary.BigEndian.PutUint32(header[4:8], DefaultMaxFramePayloadSize+1)
	buf.Write(header)

	_, err := NewConn(&buf).ReadFrame()
	require.ErrorContains(t, err, "exceeds limit")
}

func TestCheckMagicV2ConsumesMagic(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()

	want := []byte("payload")
	go func() {
		defer client.Close()
		_, _ = client.Write(append([]byte(MagicV2), want...))
	}()

	out, isV2, err := CheckMagic(server)
	require.NoError(t, err)
	require.True(t, isV2)

	got := make([]byte, len(want))
	_, err = io.ReadFull(out, got)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestWriteMagicIfV2(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteMagicIfV2(&buf, ProtocolV1))
	require.Empty(t, buf.Bytes())

	require.NoError(t, WriteMagicIfV2(&buf, ProtocolV2))
	require.Equal(t, []byte(MagicV2), buf.Bytes())
}

func TestCheckMagicV1PreservesReadBytes(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()

	want := []byte("legacy payload")
	go func() {
		defer client.Close()
		_, _ = client.Write(want)
	}()

	out, isV2, err := CheckMagic(server)
	require.NoError(t, err)
	require.False(t, isV2)

	got, err := io.ReadAll(out)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestValidateClientHello(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	require.NoError(t, ValidateClientHello(hello))
	require.Len(t, hello.Capabilities.Crypto.ClientRandom, CryptoRandomSize)
	require.ElementsMatch(t, []string{
		AEADAlgorithmAES256GCM,
		AEADAlgorithmXChaCha20Poly1305,
	}, hello.Capabilities.Crypto.Algorithms)

	hello.Capabilities.Message.Codecs = []string{"unknown"}
	require.ErrorContains(t, ValidateClientHello(hello), "unsupported message codec")
}

func TestValidateClientHelloRejectsInvalidCrypto(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	hello.Capabilities.Crypto.ClientRandom = hello.Capabilities.Crypto.ClientRandom[:CryptoRandomSize-1]
	require.ErrorContains(t, ValidateClientHello(hello), "invalid crypto client random length")

	hello = mustClientHello(t, BootstrapInfo{})
	hello.Capabilities.Crypto.Algorithms = []string{"unknown"}
	require.ErrorContains(t, ValidateClientHello(hello), "no supported crypto algorithm")
}

func TestPreferredAEADAlgorithms(t *testing.T) {
	require.ElementsMatch(t, []string{
		AEADAlgorithmAES256GCM,
		AEADAlgorithmXChaCha20Poly1305,
	}, PreferredAEADAlgorithms())
}

func TestNewServerHelloSelectsFirstSupportedAEADAlgorithm(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	hello.Capabilities.Crypto.Algorithms = []string{"future-aead", AEADAlgorithmXChaCha20Poly1305, AEADAlgorithmAES256GCM}

	serverHello, err := NewServerHello(hello)
	require.NoError(t, err)
	require.Equal(t, MessageCodecJSON, serverHello.Selected.Message.Codec)
	require.Equal(t, UDPPacketCodecBinary, serverHello.Selected.Message.UDPPacketCodec)
	require.Equal(t, AEADAlgorithmXChaCha20Poly1305, serverHello.Selected.Crypto.Algorithm)
	require.Len(t, serverHello.Selected.Crypto.ServerRandom, CryptoRandomSize)
}

func TestUDPPacketCodecNegotiationFallbackAndValidation(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	serverHello, err := NewServerHello(hello)
	require.NoError(t, err)
	require.Equal(t, UDPPacketCodecBinary, serverHello.Selected.Message.UDPPacketCodec)
	require.NoError(t, ValidateServerHelloForClient(hello, serverHello))

	legacyHello := hello
	legacyHello.Capabilities.Message.UDPPacketCodecs = nil
	legacyServerHello, err := NewServerHello(legacyHello)
	require.NoError(t, err)
	require.Empty(t, legacyServerHello.Selected.Message.UDPPacketCodec)
	require.NoError(t, ValidateServerHelloForClient(legacyHello, legacyServerHello))

	unknownOffer := hello
	unknownOffer.Capabilities.Message.UDPPacketCodecs = []string{"unknown"}
	unknownServerHello, err := NewServerHello(unknownOffer)
	require.NoError(t, err)
	require.Empty(t, unknownServerHello.Selected.Message.UDPPacketCodec)

	rejected := serverHello
	rejected.Selected.Message.UDPPacketCodec = "unknown"
	require.ErrorContains(t, ValidateServerHelloForClient(hello, rejected), "unsupported selected UDP packet codec")

	unadvertised := serverHello
	unadvertised.Selected.Message.UDPPacketCodec = UDPPacketCodecBinary
	require.ErrorContains(t, ValidateServerHelloForClient(legacyHello, unadvertised), "was not advertised")
}

func TestNewClientCryptoContextValidatesServerHello(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	serverHello, err := NewServerHello(hello)
	require.NoError(t, err)
	clientHelloPayload, serverHelloPayload := mustCryptoTranscriptPayloads(t, hello, serverHello)

	ctx, err := NewClientCryptoContext(clientHelloPayload, serverHelloPayload)
	require.NoError(t, err)
	require.Equal(t, serverHello.Selected.Crypto.Algorithm, ctx.Algorithm)
	require.Len(t, ctx.TranscriptHash, 32)

	tampered := serverHello
	tampered.Selected.Crypto.ServerRandom = append([]byte(nil), serverHello.Selected.Crypto.ServerRandom...)
	tampered.Selected.Crypto.ServerRandom[0] ^= 0xff
	_, tamperedServerHelloPayload := mustCryptoTranscriptPayloads(t, hello, tampered)
	tamperedCtx, err := NewClientCryptoContext(clientHelloPayload, tamperedServerHelloPayload)
	require.NoError(t, err)
	require.NotEqual(t, ctx.TranscriptHash, tamperedCtx.TranscriptHash)
}

func TestNewCryptoContextBindsFullClientHelloPayload(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{
		Transport: "tcp",
		TLS:       true,
		TCPMux:    true,
	})
	serverHello, err := NewServerHello(hello)
	require.NoError(t, err)
	clientHelloPayload, serverHelloPayload := mustCryptoTranscriptPayloads(t, hello, serverHello)

	ctx := NewCryptoContext(serverHello.Selected.Crypto.Algorithm, clientHelloPayload, serverHelloPayload)

	tamperedHello := hello
	tamperedHello.Bootstrap.TLS = false
	tamperedClientHelloPayload, _ := mustCryptoTranscriptPayloads(t, tamperedHello, serverHello)
	tamperedCtx := NewCryptoContext(serverHello.Selected.Crypto.Algorithm, tamperedClientHelloPayload, serverHelloPayload)
	require.NotEqual(t, ctx.TranscriptHash, tamperedCtx.TranscriptHash)
}

func TestNewClientCryptoContextRejectsUnknownServerSelection(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	serverHello, err := NewServerHello(hello)
	require.NoError(t, err)

	serverHello.Selected.Crypto.Algorithm = "unknown"
	clientHelloPayload, serverHelloPayload := mustCryptoTranscriptPayloads(t, hello, serverHello)
	_, err = NewClientCryptoContext(clientHelloPayload, serverHelloPayload)
	require.ErrorContains(t, err, "unknown selected crypto algorithm")
}

func TestNewClientCryptoContextRejectsUnadvertisedServerSelection(t *testing.T) {
	hello := mustClientHello(t, BootstrapInfo{})
	hello.Capabilities.Crypto.Algorithms = []string{AEADAlgorithmAES256GCM}
	serverHello, err := NewServerHello(hello)
	require.NoError(t, err)

	serverHello.Selected.Crypto.Algorithm = AEADAlgorithmXChaCha20Poly1305
	clientHelloPayload, serverHelloPayload := mustCryptoTranscriptPayloads(t, hello, serverHello)
	_, err = NewClientCryptoContext(clientHelloPayload, serverHelloPayload)
	require.ErrorContains(t, err, "selected crypto algorithm was not advertised by client")
}

func mustClientHello(t *testing.T, bootstrap BootstrapInfo) ClientHello {
	t.Helper()

	hello, err := NewClientHello(bootstrap)
	require.NoError(t, err)
	return hello
}

func mustCryptoTranscriptPayloads(t *testing.T, hello ClientHello, serverHello ServerHello) ([]byte, []byte) {
	t.Helper()

	clientHelloFrame, err := NewJSONFrame(FrameTypeClientHello, hello)
	require.NoError(t, err)
	serverHelloFrame, err := NewJSONFrame(FrameTypeServerHello, serverHello)
	require.NoError(t, err)
	return clientHelloFrame.Payload, serverHelloFrame.Payload
}

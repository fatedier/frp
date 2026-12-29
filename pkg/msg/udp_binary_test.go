// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package msg

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/proto/wire"
)

func TestUDPPacketBinaryRoundTrip(t *testing.T) {
	payload := bytes.Repeat([]byte{0xa5}, 1472)
	in := &UDPPacket{
		Content: payload,
		LocalAddr: &net.UDPAddr{
			IP:   net.ParseIP("2001:db8::1"),
			Port: 1234,
			Zone: "en0",
		},
		RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321},
	}
	body, err := EncodeUDPPacketBinary(in)
	require.NoError(t, err)
	out, err := DecodeUDPPacketBinary(body)
	require.NoError(t, err)
	clear(body) // The public decoder must own the content and both addresses.
	require.Equal(t, in.Content, out.Content)
	require.Equal(t, in.LocalAddr.String(), out.LocalAddr.String())
	require.Equal(t, in.RemoteAddr.String(), out.RemoteAddr.String())
}

func TestEncodeUDPPacketBinaryIndependentBuffers(t *testing.T) {
	packet := &UDPPacket{
		Content:    []byte("udp"),
		RemoteAddr: &net.UDPAddr{IP: net.IP{203, 0, 113, 9}, Port: 54321},
	}
	first, err := EncodeUDPPacketBinary(packet)
	require.NoError(t, err)
	second, err := EncodeUDPPacketBinary(packet)
	require.NoError(t, err)
	clear(second)
	clear(packet.Content)
	clear(packet.RemoteAddr.IP)
	require.NoError(t, NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{}).WriteMsg(packet))
	require.Equal(t, []byte{2, 4, 203, 0, 113, 9, 0xd4, 0x31, 0, 0, 3, 'u', 'd', 'p'}, first)
}

func TestUDPPacketBinarySizesAndOptionalLocalAddress(t *testing.T) {
	for _, size := range []int{0, 32, 128, 512, 1200, 1472, 4096, 49107, 65507} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			in := &UDPPacket{
				Content:    bytes.Repeat([]byte{byte(size)}, size),
				RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321},
			}
			body, err := EncodeUDPPacketBinary(in)
			require.NoError(t, err)
			out, err := DecodeUDPPacketBinary(body)
			require.NoError(t, err)
			require.Equal(t, len(in.Content), len(out.Content))
			if size == 0 {
				require.Empty(t, out.Content)
			} else {
				require.Equal(t, in.Content, out.Content)
			}
		})
	}
}

func TestUDPPacketBinaryMalformed(t *testing.T) {
	valid, err := EncodeUDPPacketBinary(&UDPPacket{
		Content:    []byte("payload"),
		RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321},
	})
	require.NoError(t, err)
	tests := [][]byte{
		{0x80, 0, 0},
		{0x02, 4, 1, 2},
		{0x02, 4, 1, 2, 3, 4, 0xd4},
		append(append([]byte(nil), valid...), 0),
	}
	for _, malformed := range tests {
		_, err := DecodeUDPPacketBinary(malformed)
		require.Error(t, err)
	}
	_, err = DecodeUDPPacketBinary([]byte{0, 0, 0})
	require.ErrorContains(t, err, "missing remote address")
	payloadLengthOffset := len(valid) - len("payload") - 2
	invalidPayloadLength := append([]byte(nil), valid...)
	binary.BigEndian.PutUint16(invalidPayloadLength[payloadLengthOffset:payloadLengthOffset+2], 0xffff)
	_, err = DecodeUDPPacketBinary(invalidPayloadLength)
	require.ErrorContains(t, err, "payload length")
	truncatedPayload := append([]byte(nil), valid[:payloadLengthOffset+2]...)
	binary.BigEndian.PutUint16(truncatedPayload[payloadLengthOffset:payloadLengthOffset+2], 1)
	_, err = DecodeUDPPacketBinary(truncatedPayload)
	require.ErrorContains(t, err, "truncated UDP payload")
	_, err = DecodeUDPPacketBinary(make([]byte, wire.DefaultMaxFramePayloadSize))
	require.ErrorContains(t, err, "frame payload length")

	badIPv4Zone := []byte{2, 4, 203, 0, 113, 9, 0xd4, 0x31, 1, 'z', 0, 0}
	_, err = DecodeUDPPacketBinary(badIPv4Zone)
	require.ErrorContains(t, err, "IPv4 zone")
	badFamily := []byte{2, 9, 0, 0}
	_, err = DecodeUDPPacketBinary(badFamily)
	require.ErrorContains(t, err, "unknown address family")
	badUTF8 := make([]byte, 0, 24)
	badUTF8 = append(badUTF8, 2, 6)
	badUTF8 = append(badUTF8, make([]byte, 16)...)
	badUTF8 = append(badUTF8, 0, 1, 1, 0xff, 0, 0)
	_, err = DecodeUDPPacketBinary(badUTF8)
	require.ErrorContains(t, err, "UTF-8")
}

func TestUDPPacketBinaryEncodeRejectsInvalidPackets(t *testing.T) {
	_, err := EncodeUDPPacketBinary(&UDPPacket{})
	require.ErrorContains(t, err, "missing remote address")
	_, err = EncodeUDPPacketBinary(&UDPPacket{
		LocalAddr: &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1234},
	})
	require.ErrorContains(t, err, "missing remote address")
	_, err = EncodeUDPPacketBinary(&UDPPacket{
		Content:    make([]byte, MaxUDPPayloadSize+1),
		RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321},
	})
	require.ErrorContains(t, err, "exceeds limit")
	_, err = EncodeUDPPacketBinary(&UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 1, Zone: "bad"}})
	require.ErrorContains(t, err, "IPv4 zone")
	_, err = EncodeUDPPacketBinary(&UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 1, Zone: string(bytes.Repeat([]byte{'z'}, 256))}})
	require.ErrorContains(t, err, "zone exceeds")
	_, err = EncodeUDPPacketBinary(&UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 1, Zone: string([]byte{0xff})}})
	require.ErrorContains(t, err, "UTF-8")
	_, err = EncodeUDPPacketBinary(&UDPPacket{RemoteAddr: &net.UDPAddr{Port: -1}})
	require.ErrorContains(t, err, "port out of range")
	_, err = EncodeUDPPacketBinary(&UDPPacket{RemoteAddr: &net.UDPAddr{Port: 65536}})
	require.ErrorContains(t, err, "port out of range")
	_, err = EncodeUDPPacketBinary(&UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.IP{1, 2, 3}}})
	require.ErrorContains(t, err, "invalid IP")
	_, err = EncodeUDPPacketBinary(&UDPPacket{
		Content:    make([]byte, MaxUDPPayloadSize),
		RemoteAddr: &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Zone: string(bytes.Repeat([]byte{'z'}, 255))},
	})
	require.ErrorContains(t, err, "frame payload length")
}

func TestV2BinaryUDPPacketReadWriterWriteMsgMatchesEncoder(t *testing.T) {
	remoteIPv4 := &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321}
	for _, tc := range []struct {
		name    string
		packet  UDPPacket
		asValue bool
	}{
		{
			name: "IPv4 pointer with local address",
			packet: UDPPacket{
				Content:    []byte{0x00, 0xa5, 0xff},
				LocalAddr:  &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1234},
				RemoteAddr: remoteIPv4,
			},
		},
		{
			name:   "IPv4 pointer without local address and with nil payload",
			packet: UDPPacket{RemoteAddr: remoteIPv4},
		},
		{
			name:    "IPv4 value",
			packet:  UDPPacket{Content: []byte("udp"), RemoteAddr: remoteIPv4},
			asValue: true,
		},
		{
			name: "IPv6 with zones and empty slice",
			packet: UDPPacket{
				Content:    []byte{},
				LocalAddr:  &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 1234, Zone: "en0"},
				RemoteAddr: &net.UDPAddr{IP: net.ParseIP("fe80::2"), Port: 54321, Zone: "en1"},
			},
		},
		{
			name: "IPv6 remote only at frame limit",
			packet: UDPPacket{
				Content:    bytes.Repeat([]byte{0x5a}, MaxUDPPayloadSize),
				RemoteAddr: &net.UDPAddr{IP: net.ParseIP("fe80::2"), Port: 54321, Zone: "eth0"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectedBody, err := EncodeUDPPacketBinary(&tc.packet)
			require.NoError(t, err)

			var buf countingBuffer
			rw := NewV2BinaryUDPPacketReadWriter(&buf)
			var message Message = &tc.packet
			if tc.asValue {
				message = tc.packet
			}
			require.NoError(t, rw.WriteMsg(message))
			require.Equal(t, 1, buf.writes)
			payload := binary.BigEndian.AppendUint16(nil, V2TypeUDPPacketBinary)
			require.Equal(t, expectedV2MessageBytes(append(payload, expectedBody...)), buf.Bytes())

			var out UDPPacket
			require.NoError(t, rw.ReadMsgInto(&out))
			require.Equal(t, len(out.Content), cap(out.Content))
			if len(tc.packet.Content) == 0 {
				require.Nil(t, out.Content)
			} else {
				require.Equal(t, tc.packet.Content, out.Content)
			}
		})
	}
}

func TestV2BinaryUDPPacketWriteRejectsInvalidPacket(t *testing.T) {
	var buf countingBuffer
	rw := NewV2BinaryUDPPacketReadWriter(&buf)
	require.EqualError(t, rw.WriteMsg((*UDPPacket)(nil)), "nil UDP packet")
	require.EqualError(t, rw.WriteMsg(UDPPacket{}), "UDP packet missing remote address")
	packet := &UDPPacket{
		Content:    make([]byte, MaxUDPPayloadSize+1),
		RemoteAddr: &net.UDPAddr{IP: net.ParseIP("fe80::2"), Zone: "eth00"},
	}
	require.EqualError(t, rw.WriteMsg(packet), "UDP payload length 65508 exceeds limit 65507")
	packet.Content = packet.Content[:MaxUDPPayloadSize]
	require.EqualError(t, rw.WriteMsg(packet), "v2 frame payload length 65537 exceeds limit 65536")
	packet.LocalAddr = &net.UDPAddr{Port: -1}
	packet.RemoteAddr.Port = 65536
	require.EqualError(t, rw.WriteMsg(packet), "local address: port out of range: -1")
	packet.LocalAddr = nil
	require.EqualError(t, rw.WriteMsg(packet), "remote address: port out of range: 65536")
	require.Zero(t, buf.writes)

	packet.RemoteAddr = &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321}
	require.NoError(t, rw.WriteMsg(packet))
	require.Equal(t, 1, buf.writes)
}

type udpFrameRecorder struct {
	io.Reader
	mu     sync.Mutex
	frames [][]byte
	err    error
}

func (w *udpFrameRecorder) Write(p []byte) (int, error) {
	if len(p) != cap(p) {
		return 0, fmt.Errorf("frame length %d differs from capacity %d", len(p), cap(p))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	w.frames = append(w.frames, bytes.Clone(p))
	return len(p), nil
}

func TestV2BinaryUDPPacketWriteAlternatingSizes(t *testing.T) {
	w := &udpFrameRecorder{err: io.ErrClosedPipe}
	rw := NewV2BinaryUDPPacketReadWriter(w)
	packet := &UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321}}
	require.ErrorIs(t, rw.WriteMsg(packet), io.ErrClosedPipe)
	w.err = nil

	for i, size := range []int{MaxUDPPayloadSize, 0, 1472, 1, MaxUDPPayloadSize, 64} {
		packet.Content = bytes.Repeat([]byte{byte(i + 1)}, size)
		require.NoError(t, rw.WriteMsg(packet))
		require.Len(t, w.frames, i+1)
		// Binary message type, remote-only flags, IPv4 address, port and empty zone.
		payload := binary.BigEndian.AppendUint16([]byte{0, 19, 2, 4, 203, 0, 113, 9, 0xd4, 0x31, 0}, uint16(size))
		require.Equal(t, expectedV2MessageBytes(append(payload, packet.Content...)), w.frames[i])
	}
}

func TestV2BinaryUDPPacketConcurrentWrites(t *testing.T) {
	packets := make([]UDPPacket, 32)
	want := make([][]byte, len(packets))
	for i := range packets {
		packets[i] = UDPPacket{
			Content:    bytes.Repeat([]byte{byte(i)}, 64+i*32),
			RemoteAddr: &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 1000 + i},
		}
		body, err := EncodeUDPPacketBinary(&packets[i])
		require.NoError(t, err)
		payload := binary.BigEndian.AppendUint16(nil, V2TypeUDPPacketBinary)
		want[i] = expectedV2MessageBytes(append(payload, body...))
	}

	var w udpFrameRecorder
	rw := NewV2BinaryUDPPacketReadWriter(&w)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range packets {
		wg.Go(func() {
			<-start
			if err := rw.WriteMsg(&packets[i]); err != nil {
				t.Errorf("write packet %d: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	require.ElementsMatch(t, want, w.frames)
}

func TestV2BinaryUDPPacketReadWriterPreservesOtherMessages(t *testing.T) {
	var buf countingBuffer
	rw := NewV2BinaryUDPPacketReadWriter(&buf)
	in := &UDPPacket{Content: []byte("udp"), RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321}}
	require.NoError(t, rw.WriteMsg(in))
	require.Equal(t, 1, buf.writes)
	start := buf.Len()
	ping := &Ping{Timestamp: 7}
	want, err := EncodeV2MessageFrame(ping)
	require.NoError(t, err)
	require.NoError(t, rw.WriteMsg(ping))
	require.Equal(t, 2, buf.writes)
	require.Equal(t, expectedV2MessageBytes(want.Payload), buf.Bytes()[start:])
	frameConn := wire.NewConn(&buf)
	frame, err := frameConn.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, V2TypeUDPPacketBinary, binary.BigEndian.Uint16(frame.Payload[:2]))
	frame, err = frameConn.ReadFrame()
	require.NoError(t, err)
	require.Equal(t, V2TypePing, binary.BigEndian.Uint16(frame.Payload[:2]))
}

func TestV2BinaryUDPPacketReadsAreIndependent(t *testing.T) {
	rw := NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{})
	remote := &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321}
	for _, content := range []string{"one", "two", "end"} {
		require.NoError(t, rw.WriteMsg(&UDPPacket{Content: []byte(content), RemoteAddr: remote}))
	}

	m, err := rw.ReadMsg()
	require.NoError(t, err)
	first := m.(*UDPPacket)
	var second UDPPacket
	require.NoError(t, rw.ReadMsgInto(&second))
	m, err = rw.ReadMsg()
	require.NoError(t, err)
	last := m.(*UDPPacket)
	require.Equal(t, []byte("end"), last.Content)
	clear(last.Content)
	require.Equal(t, []byte("one"), first.Content)
	require.Equal(t, []byte("two"), second.Content)
	require.Equal(t, len(first.Content), cap(first.Content))
	require.Equal(t, len(second.Content), cap(second.Content))
}

func TestV2BinaryUDPPacketReadWriterRoundTripAndCodecInvariant(t *testing.T) {
	in := &UDPPacket{Content: []byte("udp"), RemoteAddr: &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 54321}}
	var binaryStream bytes.Buffer
	binaryWriter, err := NewUDPPacketReadWriter(&binaryStream, wire.ProtocolV2, wire.UDPPacketCodecBinary)
	require.NoError(t, err)
	require.NoError(t, binaryWriter.WriteMsg(in))
	binaryReader, err := NewUDPPacketReadWriter(&binaryStream, wire.ProtocolV2, wire.UDPPacketCodecBinary)
	require.NoError(t, err)
	out, err := binaryReader.ReadMsg()
	require.NoError(t, err)
	require.Equal(t, in.Content, out.(*UDPPacket).Content)

	for _, read := range []func(ReadWriter) error{
		func(rw ReadWriter) error {
			_, err := rw.ReadMsg()
			return err
		},
		func(rw ReadWriter) error {
			return rw.ReadMsgInto(&UDPPacket{})
		},
	} {
		var jsonStream bytes.Buffer
		require.NoError(t, NewReadWriter(&jsonStream, wire.ProtocolV2).WriteMsg(in))
		negotiatedReader, err := NewUDPPacketReadWriter(&jsonStream, wire.ProtocolV2, wire.UDPPacketCodecBinary)
		require.NoError(t, err)
		require.ErrorContains(t, read(negotiatedReader), "JSON UDP packet after binary codec negotiation")
	}

	var fallbackStream bytes.Buffer
	fallbackWriter, err := NewUDPPacketReadWriter(&fallbackStream, wire.ProtocolV2, "")
	require.NoError(t, err)
	require.NoError(t, fallbackWriter.WriteMsg(in))
	frame, err := wire.NewConn(&fallbackStream).ReadFrame()
	require.NoError(t, err)
	require.Equal(t, V2TypeUDPPacket, binary.BigEndian.Uint16(frame.Payload[:2]))
}

func TestNewUDPPacketReadWriterDefaultProtocolUsesV1(t *testing.T) {
	var stream bytes.Buffer
	rw, err := NewUDPPacketReadWriter(&stream, "", "")
	require.NoError(t, err)
	require.IsType(t, &V1ReadWriter{}, rw)
	require.NoError(t, rw.WriteMsg(&UDPPacket{Content: []byte("legacy")}))
	require.Equal(t, TypeUDPPacket, stream.Bytes()[0])
}

func TestNewUDPPacketReadWriterRejectsInvalidSelection(t *testing.T) {
	for _, tc := range []struct {
		name           string
		wireProtocol   string
		udpPacketCodec string
		errorSubstring string
	}{
		{
			name:           "binary codec over v1",
			wireProtocol:   wire.ProtocolV1,
			udpPacketCodec: wire.UDPPacketCodecBinary,
			errorSubstring: "requires wire protocol v2",
		},
		{
			name:           "binary codec over default protocol",
			udpPacketCodec: wire.UDPPacketCodecBinary,
			errorSubstring: "requires wire protocol v2",
		},
		{
			name:           "unknown v2 codec",
			wireProtocol:   wire.ProtocolV2,
			udpPacketCodec: "unknown",
			errorSubstring: "unsupported UDP packet codec",
		},
		{
			name:           "unknown wire protocol",
			wireProtocol:   "unknown",
			errorSubstring: "unsupported wire protocol",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw, err := NewUDPPacketReadWriter(&bytes.Buffer{}, tc.wireProtocol, tc.udpPacketCodec)
			require.Nil(t, rw)
			require.ErrorContains(t, err, tc.errorSubstring)
		})
	}
}

func FuzzDecodeUDPPacketBinary(f *testing.F) {
	f.Add([]byte{0, 0, 0})
	f.Add([]byte{2, 4, 203, 0, 113, 9, 0xd4, 0x31, 0, 0, 1})
	f.Fuzz(func(t *testing.T, body []byte) {
		_, _ = DecodeUDPPacketBinary(body)
	})
}

func TestReadUDPMsgIntoAlternating(t *testing.T) {
	rw := NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{})
	conn := NewConn(nil, rw)
	var dst UDPPacket
	for _, tc := range udpBenchmarkCases(64) {
		require.NoError(t, rw.WriteMsg(tc.packet))
		m, err := ReadUDPMsg(conn, &dst)
		require.NoError(t, err)
		require.Same(t, &dst, m)
		clear(rw.readBuf)
		udpBenchmarkValidatePacket(t, &dst, tc.packet)

		ping := &Ping{Timestamp: 42}
		require.NoError(t, rw.WriteMsg(ping))
		m, err = conn.ReadUDPMsg(&dst)
		require.NoError(t, err)
		require.Equal(t, ping, m)
		udpBenchmarkValidatePacket(t, &dst, tc.packet)
	}

	empty := &UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.IP{192, 0, 2, 3}, Port: 42}}
	require.NoError(t, rw.WriteMsg(empty))
	require.NoError(t, conn.ReadUDPPacketOnlyInto(&dst))
	require.Equal(t, *empty, dst)
}

func TestReadUDPMsgIntoMalformedPreservesDestination(t *testing.T) {
	var stream bytes.Buffer
	rw := NewV2BinaryUDPPacketReadWriter(&stream)
	original := udpBenchmarkCases(64)[3].packet
	require.NoError(t, rw.WriteMsg(original))
	var dst UDPPacket
	require.NoError(t, rw.ReadMsgInto(&dst))

	valid, err := EncodeUDPPacketBinary(udpBenchmarkCases(8)[1].packet)
	require.NoError(t, err)
	// Truncate after a complete local address, in the remote address, and in the payload.
	for _, body := range [][]byte{valid[:9], valid[:13], valid[:18], valid[:len(valid)-1], append(valid, 0)} {
		payload := binary.BigEndian.AppendUint16(nil, V2TypeUDPPacketBinary)
		require.NoError(t, rw.conn.WriteFrame(&wire.Frame{Type: wire.FrameTypeMessage, Payload: append(payload, body...)}))
		_, err = rw.ReadUDPMsgInto(&dst)
		require.Error(t, err)
		udpBenchmarkValidatePacket(t, &dst, original)
	}

	require.NoError(t, NewV2ReadWriter(&stream).WriteMsg(&UDPPacket{}))
	_, err = rw.ReadUDPMsgInto(&dst)
	require.ErrorContains(t, err, "JSON UDP packet after binary codec negotiation")
	udpBenchmarkValidatePacket(t, &dst, original)
}

func TestV2ReadBufferRetention(t *testing.T) {
	jsonRW := NewV2ReadWriter(&bytes.Buffer{})
	binaryRW := NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{})
	for _, tc := range []struct {
		rw  ReadWriter
		buf *[]byte
	}{
		{jsonRW, &jsonRW.readBuf},
		{binaryRW, &binaryRW.readBuf},
	} {
		for _, size := range []int{64, maxRetainedReadBufSize + 1, 64} {
			packet := udpBenchmarkCases(size)[0].packet
			require.NoError(t, tc.rw.WriteMsg(packet))
			first, err := tc.rw.ReadMsg()
			require.NoError(t, err)
			require.Equal(t, size > maxRetainedReadBufSize, *tc.buf == nil)
			require.NoError(t, tc.rw.WriteMsg(packet))
			var dst UDPPacket
			require.NoError(t, tc.rw.ReadMsgInto(&dst))
			require.Equal(t, size > maxRetainedReadBufSize, *tc.buf == nil)
			clear(*tc.buf)
			clear(dst.Content)
			udpBenchmarkValidatePacket(t, first.(*UDPPacket), packet)
		}
	}
}

func TestUDPJSONFallbackClearsOmittedFields(t *testing.T) {
	for _, protocol := range []string{wire.ProtocolV1, wire.ProtocolV2} {
		t.Run(protocol, func(t *testing.T) {
			conn := NewConn(nil, NewReadWriter(&bytes.Buffer{}, protocol))
			dst := *udpBenchmarkCases(64)[1].packet
			require.NoError(t, conn.WriteMsg(&UDPPacket{}))
			require.NoError(t, ReadUDPPacketOnlyInto(conn, &dst))
			require.Zero(t, dst)

			for _, want := range []Message{&Ping{Timestamp: 42}, &UDPPacket{Content: []byte("fresh")}} {
				dst = *udpBenchmarkCases(64)[1].packet
				require.NoError(t, conn.WriteMsg(want))
				got, err := conn.ReadUDPMsg(&dst)
				require.NoError(t, err)
				require.Equal(t, want, got)
				require.Zero(t, dst)
			}
		})
	}
}

func TestReadUDPMsgIntoReusesStorage(t *testing.T) {
	rw := NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{})
	shared := &net.UDPAddr{IP: make(net.IP, 0, 16)}
	dst := UDPPacket{Content: make([]byte, 0, 128), LocalAddr: shared, RemoteAddr: shared}
	payload := &dst.Content[:1][0]
	remoteIP := &shared.IP[:1][0]
	for _, tc := range udpBenchmarkCases(64)[1:] {
		require.NoError(t, rw.WriteMsg(tc.packet))
		_, err := rw.ReadUDPMsgInto(&dst)
		require.NoError(t, err)
		udpBenchmarkValidatePacket(t, &dst, tc.packet)
		require.Same(t, payload, &dst.Content[0])
		require.Same(t, shared, dst.RemoteAddr)
		require.Same(t, remoteIP, &dst.RemoteAddr.IP[0])
	}
}

func TestReadUDPMsgIntoSeparatesOverlappingIPStorage(t *testing.T) {
	v4Local := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 1111}
	v4Remote := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 2222}
	v6Local := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3333}
	v6Remote := &net.UDPAddr{IP: net.ParseIP("2001:db8::2"), Port: 4444}

	t.Run("copied struct sharing IP slice", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			pkt  *UDPPacket
			cap  int
		}{
			{
				name: "ipv4",
				pkt:  &UDPPacket{Content: []byte("v4"), LocalAddr: v4Local, RemoteAddr: v4Remote},
				cap:  net.IPv4len,
			},
			{
				name: "ipv6",
				pkt:  &UDPPacket{Content: []byte("v6"), LocalAddr: v6Local, RemoteAddr: v6Remote},
				cap:  net.IPv6len,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, useReadMsgInto := range []bool{false, true} {
					rw := NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{})
					local := &net.UDPAddr{IP: make(net.IP, 0, tc.cap)}
					remote := *local
					dst := UDPPacket{Content: make([]byte, 0, 32), LocalAddr: local, RemoteAddr: &remote}

					require.NoError(t, rw.WriteMsg(tc.pkt))
					if useReadMsgInto {
						require.NoError(t, rw.ReadMsgInto(&dst))
					} else {
						_, err := rw.ReadUDPMsgInto(&dst)
						require.NoError(t, err)
					}
					udpBenchmarkValidatePacket(t, &dst, tc.pkt)
					require.Same(t, local, dst.LocalAddr)
					require.NotSame(t, &dst.LocalAddr.IP[0], &dst.RemoteAddr.IP[0])
				}
			})
		}
	})

	t.Run("partial overlap and capacity crossing", func(t *testing.T) {
		cases := []struct {
			name    string
			makeDst func() UDPPacket
			pkt     *UDPPacket
		}{
			{
				name: "partial overlap ipv4",
				makeDst: func() UDPPacket {
					var buf [16]byte
					return UDPPacket{
						Content:    make([]byte, 0, 16),
						LocalAddr:  &net.UDPAddr{IP: buf[:4]},
						RemoteAddr: &net.UDPAddr{IP: buf[2:6]},
					}
				},
				pkt: &UDPPacket{Content: []byte("ov"), LocalAddr: v4Local, RemoteAddr: v4Remote},
			},
			{
				name: "capacity crossing ipv6 local ipv4 remote",
				makeDst: func() UDPPacket {
					var buf [32]byte
					return UDPPacket{
						Content:    make([]byte, 0, 16),
						LocalAddr:  &net.UDPAddr{IP: buf[:4]},
						RemoteAddr: &net.UDPAddr{IP: buf[4:8]},
					}
				},
				pkt: &UDPPacket{Content: []byte("cx"), LocalAddr: v6Local, RemoteAddr: v4Remote},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rw := NewV2BinaryUDPPacketReadWriter(&bytes.Buffer{})
				dst := tc.makeDst()
				require.NoError(t, rw.WriteMsg(tc.pkt))
				_, err := rw.ReadUDPMsgInto(&dst)
				require.NoError(t, err)
				udpBenchmarkValidatePacket(t, &dst, tc.pkt)
				require.False(t, ipStorageOverlaps(dst.LocalAddr.IP, dst.RemoteAddr.IP, len(dst.LocalAddr.IP), len(dst.RemoteAddr.IP)))
			})
		}
	})

	t.Run("adjacent non-overlapping storage stays zero alloc", func(t *testing.T) {
		var storage struct {
			localIP  [16]byte
			remoteIP [16]byte
		}
		pkt := &UDPPacket{Content: []byte("adj"), LocalAddr: v6Local, RemoteAddr: v6Remote}
		body, err := EncodeUDPPacketBinary(pkt)
		require.NoError(t, err)
		local := net.UDPAddr{IP: storage.localIP[:0]}
		remote := net.UDPAddr{IP: storage.remoteIP[:0]}
		dst := UDPPacket{Content: make([]byte, 0, 16), LocalAddr: &local, RemoteAddr: &remote}

		require.False(t, ipStorageOverlaps(storage.localIP[:0], storage.remoteIP[:0], 16, 16))
		allocs := testing.AllocsPerRun(100, func() {
			local.IP = storage.localIP[:0]
			remote.IP = storage.remoteIP[:0]
			dst.LocalAddr = &local
			dst.RemoteAddr = &remote
			if err := decodeUDPPacketBinaryInto(body, &dst); err != nil {
				t.Fatal(err)
			}
		})
		require.Zero(t, allocs)
		udpBenchmarkValidatePacket(t, &dst, pkt)
	})
}

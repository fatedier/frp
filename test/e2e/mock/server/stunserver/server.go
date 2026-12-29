// Package stunserver provides loopback STUN Binding responses for XTCP tests.
package stunserver

import (
	"encoding/binary"
	"errors"
	"net"
	"sync"

	"github.com/fatedier/golib/net/stun"
)

type Mapping int

const (
	EasyNAT Mapping = iota
	HardNAT
	// FilteredEasyNAT advertises a stable port that discards unsolicited probes.
	FilteredEasyNAT
)

type Server struct {
	mapping Mapping
	primary *net.UDPConn
	other   *net.UDPConn
	wg      sync.WaitGroup
}

func New(mapping Mapping) *Server {
	return &Server{mapping: mapping}
}

func (s *Server) BindAddr() string { return "127.0.0.1" }

func (s *Server) BindPort() int {
	if s.primary == nil {
		return 0
	}
	return s.primary.LocalAddr().(*net.UDPAddr).Port
}

func (s *Server) Addr() string { return s.primary.LocalAddr().String() }

func (s *Server) Run() error {
	if s.primary != nil {
		return errors.New("STUN server already running")
	}
	addr := &net.UDPAddr{IP: net.ParseIP(s.BindAddr())}
	primary, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return err
	}
	other, err := net.ListenUDP("udp4", addr)
	if err != nil {
		_ = primary.Close()
		return err
	}
	s.primary, s.other = primary, other
	s.wg.Go(func() { s.serve(primary, other) })
	s.wg.Go(func() { s.serve(other, primary) })
	return nil
}

func (s *Server) Close() error {
	if s.primary == nil {
		return nil
	}
	err := errors.Join(s.primary.Close(), s.other.Close())
	s.wg.Wait()
	s.primary, s.other = nil, nil
	return err
}

func (s *Server) serve(conn, other *net.UDPConn) {
	alternate := other.LocalAddr().(*net.UDPAddr)
	var buf [1024]byte
	for {
		n, src, err := conn.ReadFromUDP(buf[:])
		if err != nil {
			return
		}
		var req stun.Message
		if err := req.UnmarshalBinary(buf[:n]); err != nil || !req.IsBindingRequest() {
			continue
		}
		mapped := *src
		switch s.mapping {
		case HardNAT:
			if conn == s.other {
				mapped.Port = offsetPort(src.Port)
			}
		case FilteredEasyNAT:
			mapped.Port = s.BindPort()
		}
		_, _ = conn.WriteToUDP(bindingResponse(req, &mapped, alternate), src)
	}
}

// Keep the real port as the first candidate. A delta above five is irregular.
func offsetPort(port int) int {
	const offset = 32000
	if port > 65535-offset {
		return port - offset
	}
	return port + offset
}

// golib validates requests but has no attribute setters. Encode only the two
// IPv4 attributes used by discovery, preserving the Binding transaction ID.
func bindingResponse(req stun.Message, mapped, other *net.UDPAddr) []byte {
	const (
		bindingSuccess = 0x0101
		magicCookie    = 0x2112a442
		xorMappedAddr  = 0x0020
		otherAddr      = 0x802c
	)
	b := make([]byte, 20+2*12)
	binary.BigEndian.PutUint16(b[0:2], bindingSuccess)
	binary.BigEndian.PutUint16(b[2:4], 2*12)
	binary.BigEndian.PutUint32(b[4:8], magicCookie)
	id := req.TransactionID()
	copy(b[8:20], id[:])

	putAddr := func(dst []byte, typ uint16, addr *net.UDPAddr, mask uint32) {
		binary.BigEndian.PutUint16(dst[0:2], typ)
		binary.BigEndian.PutUint16(dst[2:4], 8)
		dst[5] = 1 // IPv4
		binary.BigEndian.PutUint16(dst[6:8], uint16(addr.Port)^uint16(mask>>16))
		binary.BigEndian.PutUint32(dst[8:12], binary.BigEndian.Uint32(addr.IP.To4())^mask)
	}
	putAddr(b[20:32], xorMappedAddr, mapped, magicCookie)
	putAddr(b[32:44], otherAddr, other, 0)
	return b
}

package scenarios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

func TestUDPLoopback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b, err := udpBackend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	target := fmt.Sprintf("127.0.0.1:%d", b.port)
	c, err := net.Dial("udp4", target)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("FRPBENCHPING")); err != nil {
		t.Fatal(err)
	}
	var buf [64]byte
	if n, err := c.Read(buf[:]); err != nil || string(buf[:n]) != "FRPBENCHPONG" {
		t.Fatalf("readiness returned %q, %v", buf[:n], err)
	}
	for _, size := range []int{64, 1200} {
		r, elapsed, err := datagrams(ctx, target, size, 40*time.Millisecond)
		if err != nil || r.received == 0 || elapsed <= 0 {
			t.Fatalf("size %d: %+v, %v", size, r, err)
		}
	}
	cancel()
	if _, _, err := datagrams(ctx, target, 64, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestUDPRejectsMismatchedReplies(t *testing.T) {
	var lc net.ListenConfig
	s, err := lc.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := net.Dial("udp4", s.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := s.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	packet, reply := bytes.Clone(payload[:64]), make([]byte, 65)
	for seq := uint64(1); seq <= 2; seq++ {
		done := make(chan error, 1)
		go func() { done <- udpRoundTrip(c, seq, packet, reply) }()
		var buf [65]byte
		n, peer, err := s.ReadFrom(buf[:])
		if err != nil || n != 64 || binary.BigEndian.Uint64(buf[:]) != seq || !bytes.Equal(buf[8:n], payload[8:64]) {
			t.Fatalf("invalid request for sequence %d: length=%d, %v", seq, n, err)
		}
		stale := bytes.Clone(buf[:n])
		binary.BigEndian.PutUint64(stale, seq-1)
		corrupt := bytes.Clone(buf[:n])
		corrupt[n-1] ^= 1
		for _, bad := range [][]byte{stale, corrupt, buf[:n-1], buf[:n+1]} {
			if _, err := s.WriteTo(bad, peer); err != nil {
				t.Fatal(err)
			}
		}
		if seq == 1 {
			if _, err := s.WriteTo(buf[:n], peer); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("missed valid echo after stale replies: %v", err)
			}
		} else if err := <-done; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected timeout after invalid replies, got %v", err)
		}
	}
}

func TestUDPCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lc net.ListenConfig
	s, err := lc.ListenPacket(ctx, "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := datagrams(ctx, s.LocalAddr().String(), 64, time.Minute)
		done <- err
	}()
	if err := s.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var buf [64]byte
	if _, _, err := s.ReadFrom(buf[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("UDP workers did not exit")
	}
}

func TestUDPMetrics(t *testing.T) {
	s := sample("test", runner.Transport{}, time.Second)
	r := udpResults{failures: 100}
	if r.record(&s, 1200, time.Second) == nil {
		t.Fatal("accepted zero verified packets")
	}
	r.received = 900
	if err := r.record(&s, 1200, 2*time.Second); err != nil || s.Metrics["pps"] != 450 ||
		s.Metrics["MB/s"] != 0.54 || s.Metrics["loss-rate"] != 0.1 || s.Raw["verified_bytes"] != uint64(1080000) {
		t.Fatalf("incorrect UDP metrics: %+v, %v", s, err)
	}
}

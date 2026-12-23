package scenarios

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlowStream(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	b.SetDeadline(time.Now().Add(2 * time.Second))
	var verified atomic.Uint64
	done := make(chan error, 2)
	go func() { done <- slowSink(ctx, a, &verified) }()
	if n, err := readNumber(b); err != nil || n != slowBlock {
		t.Fatalf("greeting = %d, %v", n, err)
	}
	go func() { done <- slowSend(ctx, b) }()
	timeout := time.After(time.Second)
	for verified.Load() < 3*slowBlock {
		select {
		case err := <-done:
			t.Fatalf("stream ended early: %v", err)
		case <-timeout:
			t.Fatalf("only verified %d bytes", verified.Load())
		case <-time.After(time.Millisecond):
		}
	}
	// The unbuffered pipe blocks the next write while the receiver waits.
	stop()
	b.Close()
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-timeout:
			t.Fatal("stream did not stop")
		}
	}
}

func TestSlowSinkRejectsBadBlock(t *testing.T) {
	for _, kind := range []string{"out of order", "bad payload"} {
		t.Run(kind, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			b.SetDeadline(time.Now().Add(time.Second))
			var verified atomic.Uint64
			done := make(chan error, 1)
			go func() { done <- slowSink(t.Context(), a, &verified) }()
			if _, err := readNumber(b); err != nil {
				t.Fatal(err)
			}
			var frame [8 + slowBlock]byte
			binary.BigEndian.PutUint64(frame[:], 1)
			copy(frame[8:], payload[:slowBlock])
			start := time.Now()
			if _, err := b.Write(frame[:]); err != nil {
				t.Fatal(err)
			}
			// Repeat the first sequence number or corrupt the second block.
			if kind == "bad payload" {
				binary.BigEndian.PutUint64(frame[:], 2)
				frame[len(frame)-1] ^= 1
			}
			if _, err := b.Write(frame[:]); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed < slowInterval {
				t.Fatalf("receiver drained two blocks in %s", elapsed)
			}
			b.Close()
			if err := <-done; err == nil || !strings.Contains(err.Error(), kind) || verified.Load() != slowBlock {
				t.Fatalf("verified = %d, error = %v", verified.Load(), err)
			}
		})
	}
}

func TestCheckSlowVerified(t *testing.T) {
	if err := checkSlowVerified(0); err == nil || err.Error() != "slow-stream-mem: verified 0 bytes" {
		t.Errorf("checkSlowVerified(0) = %v, want zero-byte error", err)
	}
	if err := checkSlowVerified(1); err != nil {
		t.Errorf("checkSlowVerified(1) = %v, want nil", err)
	}
}

func TestGoroutineLeak(t *testing.T) {
	for _, tc := range []struct {
		server, client int
		want           float64
	}{{3, -3, 3}, {-2, 4, 4}, {-1, -1, 0}, {2, 1, 3}} {
		if got := goroutineLeak(tc.server, tc.client); got != tc.want {
			t.Errorf("goroutineLeak(%d, %d) = %v, want %v", tc.server, tc.client, got, tc.want)
		}
	}
}

func TestFramedStreams(t *testing.T) {
	ctx := t.Context()
	b, err := listen(ctx, "127.0.0.1:0", sink(blockSize))
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	target := net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: b.port}
	// A zero-byte readiness probe must leave the next streams usable.
	probe, err := dial(ctx, target.String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	probe.Close()
	cs, closeAll, err := openStreams(ctx, target.String(), 4, blockSize, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	got, err := push(cs, time.Millisecond, 0, blockSize)
	if err != nil || got < 4*blockSize || got%blockSize != 0 {
		t.Fatalf("transfer = %d, %v", got, err)
	}
}

func TestRejectBadStream(t *testing.T) {
	for _, kind := range []string{"sequence", "payload", "count", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			a.SetDeadline(time.Now().Add(time.Second))
			done := make(chan error, 1)
			go func() {
				_, err := receive(a, 4, nil)
				done <- err
			}()
			switch kind {
			case "sequence":
				writeNumber(b, 2)
			case "payload":
				writeNumber(b, 1)
				b.Write([]byte("oops"))
			case "count":
				writeNumber(b, 1)
				b.Write(payload[:4])
				writeNumber(b, 0)
				writeNumber(b, 3)
			case "truncated":
				writeNumber(b, 1)
				b.Write(payload[:2])
				b.Close()
			}
			if err := <-done; err == nil {
				t.Fatal("accepted corrupt stream")
			}
		})
	}
}

func TestEcho(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	a.SetDeadline(time.Now().Add(time.Second))
	go echo(b)
	if _, err := a.Write(payload[:echoSize]); err != nil {
		t.Fatal(err)
	}
	var reply [echoSize]byte
	if _, err := io.ReadFull(a, reply[:]); err != nil || string(reply[:]) != string(payload[:echoSize]) {
		t.Fatalf("bad echo: %v", err)
	}
}

func TestStatistics(t *testing.T) {
	mean, ramp, err := rampStats([]float64{0, 1, 8, 9, 11}, time.Second)
	if err != nil || mean != 10 || ramp != 0.6 {
		t.Fatalf("ramp = %v, %v, %v", mean, ramp, err)
	}
	if _, _, err := rampStats([]float64{0, 0}, time.Second); err == nil {
		t.Fatal("accepted zero steady throughput")
	}
	latencies := []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond}
	if percentile(latencies, 50) != 2 || percentile(latencies, 99) != 4 {
		t.Fatal("wrong nearest-rank percentile")
	}
}

func TestRampWindows(t *testing.T) {
	r := rates([]float64{0, 1e6, 2e6, 1e3}, 601*time.Millisecond)
	if len(r) != 3 || r[0] != 0 || r[1] != 5 || r[2] != 10 {
		t.Fatalf("bad full windows: %v", r)
	}
	r = rates([]float64{0, 1e6}, 300*time.Millisecond)
	if len(r) != 2 || r[0] != 0 || r[1] != 10 {
		t.Fatalf("lost data in short transfer: %v", r)
	}
}

package scenarios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"time"
)

const (
	blockSize = 32 << 10
	slowBlock = 4 << 10
	echoSize  = 1024
)

// Use the same partially compressible data in every process and iteration.
var payload = func() []byte {
	b := make([]byte, blockSize)
	r := rand.NewChaCha8([32]byte{1})
	_, _ = r.Read(b[:len(b)*3/4])
	return b
}()

type backend struct {
	port  int
	close func()
}

func listen(ctx context.Context, addr string, handle func(net.Conn) error) (*backend, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp4", addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer c.Close()
				stop := context.AfterFunc(ctx, func() { _ = c.Close() })
				defer stop()
				// A failed handler closes without a valid response. The load
				// client detects it, including in CPS error accounting. Empty
				// readiness probes may close before even the first frame.
				_ = handle(c)
			})
		}
	})
	return &backend{
		port: l.Addr().(*net.TCPAddr).Port,
		close: sync.OnceFunc(func() {
			_ = l.Close()
			cancel()
			wg.Wait()
		}),
	}, nil
}

func dial(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, err
	}
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func writeNumber(c net.Conn, n uint64) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	_, err := c.Write(b[:])
	return err
}

func readNumber(c net.Conn) (uint64, error) {
	var b [8]byte
	_, err := io.ReadFull(c, b[:])
	return binary.BigEndian.Uint64(b[:]), err
}

// A stream consists of numbered, fixed-size blocks, followed by a zero
// sequence number and the exact payload byte count. The receiver verifies
// both the pattern and the sequence before acknowledging that count.
func send(c net.Conn, duration, interval time.Duration, size int) (uint64, error) {
	frame := make([]byte, 8+size)
	copy(frame[8:], payload[:size])
	end := time.Now().Add(duration)
	var total uint64
	var tick <-chan time.Time
	if interval > 0 {
		t := time.NewTicker(interval)
		defer t.Stop()
		tick = t.C
	}
	for seq := uint64(1); ; seq++ {
		binary.BigEndian.PutUint64(frame, seq)
		if _, err := c.Write(frame); err != nil {
			return 0, err
		}
		total += uint64(size)
		if interval > 0 {
			<-tick
		}
		if !time.Now().Before(end) {
			break
		}
	}
	if err := writeNumber(c, 0); err != nil {
		return 0, err
	}
	if err := writeNumber(c, total); err != nil {
		return 0, err
	}
	ack, err := readNumber(c)
	if err != nil {
		return 0, err
	}
	if ack != total {
		return 0, fmt.Errorf("received ack for %d of %d bytes", ack, total)
	}
	return total, nil
}

func receive(c net.Conn, size int, onBlock func()) (uint64, error) {
	buf := make([]byte, size)
	var total uint64
	for seq := uint64(1); ; seq++ {
		n, err := readNumber(c)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			break
		}
		if n != seq {
			return 0, fmt.Errorf("block %d out of order, expected %d", n, seq)
		}
		if _, err := io.ReadFull(c, buf); err != nil {
			return 0, err
		}
		if !bytes.Equal(buf, payload[:size]) {
			return 0, fmt.Errorf("bad payload in block %d", n)
		}
		total += uint64(size)
		if onBlock != nil {
			onBlock()
		}
	}
	want, err := readNumber(c)
	if err != nil {
		return 0, err
	}
	if total != want || total == 0 {
		return 0, fmt.Errorf("received %d bytes, expected %d", total, want)
	}
	return total, writeNumber(c, total)
}

func sink(size int) func(net.Conn) error {
	return func(c net.Conn) error {
		if err := writeNumber(c, uint64(size)); err != nil {
			return err
		}
		_, err := receive(c, size, nil)
		return err
	}
}

func echo(c net.Conn) error {
	var b [echoSize]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		return err
	}
	_, err := c.Write(b[:])
	return err
}

// ServeSource is the RTT backend in the client namespace.
func ServeSource(ctx context.Context, addr string) error {
	b, err := listen(ctx, addr, func(c net.Conn) error {
		ns, err := readNumber(c)
		if err != nil {
			return err
		}
		_, err = send(c, time.Duration(ns), 0, blockSize)
		return err
	})
	if err != nil {
		return err
	}
	defer b.close()
	<-ctx.Done()
	return ctx.Err()
}

// Establish all streams before starting the measurement, including the
// server's greeting so that every stream is active through the proxy.
func openStreams(ctx context.Context, target string, count, size int, duration time.Duration) ([]net.Conn, func(), error) {
	conns := make([]net.Conn, 0, count)
	closeAll := func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}
	for range count {
		c, err := dial(ctx, target, duration+10*time.Second)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		conns = append(conns, c)
		n, err := readNumber(c)
		if err != nil || n != uint64(size) {
			closeAll()
			return nil, nil, fmt.Errorf("sink greeting: block size %d, expected %d (%v)", n, size, err)
		}
	}
	stop := context.AfterFunc(ctx, closeAll)
	return conns, func() { stop(); closeAll() }, nil
}

func push(conns []net.Conn, duration, interval time.Duration, size int) (uint64, error) {
	var wg sync.WaitGroup
	totals := make([]uint64, len(conns))
	errs := make([]error, len(conns))
	for i, c := range conns {
		wg.Go(func() { totals[i], errs[i] = send(c, duration, interval, size) })
	}
	wg.Wait()
	var total uint64
	for _, n := range totals {
		total += n
	}
	return total, errors.Join(errs...)
}

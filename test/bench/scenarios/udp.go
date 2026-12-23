package scenarios

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

const (
	udpWorkers = 16
	udpTimeout = 200 * time.Millisecond
)

func udpBackend(ctx context.Context) (*backend, error) {
	var lc net.ListenConfig
	c, err := lc.ListenPacket(ctx, "udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	go func() {
		defer close(done)
		defer c.Close()
		var buf [1201]byte
		for {
			n, peer, err := c.ReadFrom(buf[:])
			if err != nil {
				return
			}
			reply := buf[:n]
			switch {
			case string(reply) == runner.UDPPing:
				reply = []byte(runner.UDPPong)
			case n != 64 && n != 1200:
				continue
			}
			if _, err := c.WriteTo(reply, peer); err != nil {
				return
			}
		}
	}()
	return &backend{
		port: c.LocalAddr().(*net.UDPAddr).Port,
		close: func() {
			stop()
			_ = c.Close()
			<-done
		},
	}, nil
}

func udpRoundTrip(c net.Conn, seq uint64, packet, reply []byte) error {
	binary.BigEndian.PutUint64(packet, seq)
	if err := c.SetDeadline(time.Now().Add(udpTimeout)); err != nil {
		return err
	}
	if _, err := c.Write(packet); err != nil {
		return err
	}
	// Keep the original deadline while discarding stale or corrupt replies.
	for {
		n, err := c.Read(reply)
		if err != nil {
			return err
		}
		if bytes.Equal(reply[:n], packet) {
			return nil
		}
	}
}

type udpResults struct {
	received, failures int
}

func datagrams(ctx context.Context, target string, size int, d time.Duration) (udpResults, time.Duration, error) {
	var conns [udpWorkers]net.Conn
	var dialer net.Dialer
	for i := range conns {
		c, err := dialer.DialContext(ctx, "udp4", target)
		if err != nil {
			return udpResults{}, 0, err
		}
		defer c.Close()
		conns[i] = c
	}
	stop := context.AfterFunc(ctx, func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	defer stop()
	var wg sync.WaitGroup
	var local [udpWorkers]udpResults
	start := time.Now()
	end := start.Add(d)
	for i, c := range conns {
		wg.Go(func() {
			packet := bytes.Clone(payload[:size])
			// One extra byte distinguishes an oversized datagram from a valid echo.
			reply := make([]byte, size+1)
			// Each socket has one outstanding request and a distinct sequence.
			for seq := uint64(i + 1); ctx.Err() == nil && time.Now().Before(end); seq += udpWorkers {
				if err := udpRoundTrip(c, seq, packet, reply); err != nil {
					local[i].failures++
				} else {
					local[i].received++
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	var all udpResults
	for _, w := range local {
		all.received += w.received
		all.failures += w.failures
	}
	return all, elapsed, ctx.Err()
}

func (r udpResults) record(s *runner.Sample, size int, elapsed time.Duration) error {
	if r.received == 0 {
		return fmt.Errorf("no verified echoes (%d failures)", r.failures)
	}
	s.Elapsed = elapsed
	s.Raw["received_packets"], s.Raw["failures"] = r.received, r.failures
	s.Raw["verified_bytes"] = uint64(r.received) * uint64(size)
	s.Metrics["pps"] = float64(r.received) / elapsed.Seconds()
	s.Metrics["MB/s"] = s.Metrics["pps"] * float64(size) / 1e6
	s.Metrics["loss-rate"] = float64(r.failures) / float64(r.received+r.failures)
	return nil
}

func udpPPS(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	backend, err := udpBackend(ctx)
	if err != nil {
		return nil, err
	}
	defer backend.close()
	samples := make([]runner.Sample, 0, 4)
	for _, proxy := range []string{"udp", "sudp"} {
		t := runner.Transport{Mux: true, Pool: 1, ProxyType: proxy}
		for _, size := range []int{64, 1200} {
			s := sample(fmt.Sprintf("%s/%dB", proxy, size), t, d)
			s.Params["mode"], s.Params["proxy_type"], s.Params["packet_bytes"] = "echo", proxy, size
			s.Params["workers"], s.Params["timeout"] = udpWorkers, udpTimeout.String()
			err := b.WithPair(ctx, t, backend.port, func(ctx context.Context, p *runner.Pair) error {
				before, err := p.CPU(ctx)
				if err != nil {
					return err
				}
				r, elapsed, err := datagrams(ctx, p.Target, size, d)
				if err != nil {
					return err
				}
				if err := p.AddCPU(ctx, before, s.Metrics); err != nil {
					return err
				}
				return r.record(&s, size, elapsed)
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Case, err)
			}
			samples = append(samples, s)
		}
	}
	return samples, nil
}

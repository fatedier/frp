package scenarios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fatedier/frp/test/bench/metrics"
	"github.com/fatedier/frp/test/bench/runner"
)

const (
	slowRate     = 64 << 10
	slowInterval = time.Second * slowBlock / slowRate
)

func goroutineLeak(serverDelta, clientDelta int) float64 {
	return float64(max(0, serverDelta) + max(0, clientDelta))
}

func checkSlowVerified(verified uint64) error {
	if verified == 0 {
		return errors.New("slow-stream-mem: verified 0 bytes")
	}
	return nil
}

// Read the first block immediately, then pace each stream independently.
func slowSink(ctx context.Context, c net.Conn, verified *atomic.Uint64) error {
	if err := writeNumber(c, slowBlock); err != nil {
		// A readiness probe can close before the greeting.
		return nil
	}
	var frame [8 + slowBlock]byte
	for seq := uint64(1); ; seq++ {
		n, err := io.ReadFull(c, frame[:])
		if err != nil {
			if ctx.Err() != nil || (seq == 1 && n == 0) {
				return nil
			}
			return err
		}
		if got := binary.BigEndian.Uint64(frame[:]); got != seq {
			return fmt.Errorf("block %d out of order, expected %d", got, seq)
		}
		if !bytes.Equal(frame[8:], payload[:slowBlock]) {
			return fmt.Errorf("bad payload in block %d", seq)
		}
		verified.Add(slowBlock)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(slowInterval):
		}
	}
}

// The receiver deliberately leaves data in flight. Closing the connections
// interrupts blocked writes without sending a terminator or waiting for an ack.
func slowSend(ctx context.Context, c net.Conn) error {
	var frame [8 + slowBlock]byte
	copy(frame[8:], payload[:slowBlock])
	for seq := uint64(1); ctx.Err() == nil; seq++ {
		binary.BigEndian.PutUint64(frame[:], seq)
		if _, err := c.Write(frame[:]); err != nil && ctx.Err() == nil {
			return err
		}
	}
	return nil
}

type memory struct {
	Baseline metrics.Snapshot `json:"baseline"`
	Peak     metrics.Snapshot `json:"peak"`
	Idle     metrics.Snapshot `json:"idle"`
	Delta    int              `json:"goroutine_delta"`
}

func settled(ctx context.Context, p *runner.Pair) (metrics.Snapshot, metrics.Snapshot, error) {
	select {
	case <-ctx.Done():
		return metrics.Snapshot{}, metrics.Snapshot{}, ctx.Err()
	case <-time.After(500 * time.Millisecond):
	}
	s, errS := p.Server.Read(ctx, true)
	c, errC := p.Client.Read(ctx, true)
	return s, c, errors.Join(errS, errC)
}

func slow(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	const (
		streams = 25
		poll    = 100 * time.Millisecond
	)
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	load, stop := context.WithCancel(ctx)
	defer stop()
	var verified atomic.Uint64
	backend, err := listen(ctx, "127.0.0.1:0", func(c net.Conn) error {
		err := slowSink(load, c, &verified)
		if err != nil {
			fail(err)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	defer backend.close()
	t := runner.Transport{Mux: true, Pool: 1}
	s := sample("mux_plain/streams25", t, d)
	s.Params["streams"], s.Params["sample_interval"] = streams, poll.String()
	s.Params["bytes_per_second_per_stream"], s.Params["paced_side"] = slowRate, "receiver"
	err = b.WithPair(ctx, t, backend.port, func(ctx context.Context, p *runner.Pair) error {
		var server, client memory
		var err error
		server.Baseline, client.Baseline, err = settled(ctx, p)
		if err != nil {
			return err
		}
		conns, closeAll, err := openStreams(ctx, p.Target, streams, slowBlock, d)
		if err != nil {
			return err
		}
		stopServer := p.Server.StartPeak(ctx, poll)
		stopClient := p.Client.StartPeak(ctx, poll)
		start := time.Now()
		end := time.After(d)
		var wg sync.WaitGroup
		for _, c := range conns {
			wg.Go(func() {
				if err := slowSend(load, c); err != nil {
					fail(err)
				}
			})
		}
		select {
		case <-ctx.Done():
		case <-end:
		}
		s.Elapsed = time.Since(start)
		stop()
		closeAll()
		wg.Wait()
		backend.close()
		var errS, errC error
		server.Peak, errS = stopServer()
		client.Peak, errC = stopClient()
		if err := errors.Join(context.Cause(ctx), errS, errC); err != nil {
			return err
		}
		verifiedBytes := verified.Load()
		if err := checkSlowVerified(verifiedBytes); err != nil {
			return err
		}
		server.Idle, client.Idle, err = settled(ctx, p)
		if err != nil {
			return err
		}
		for name, m := range map[string]*memory{"frps": &server, "frpc": &client} {
			m.Delta = m.Idle.Goroutines - m.Baseline.Goroutines
			s.Raw[name] = m
			s.Metrics[name+"-peak-heap-MiB"] = m.Peak.AllocBytes / (1 << 20)
			s.Metrics[name+"-idle-heap-MiB"] = m.Idle.AllocBytes / (1 << 20)
		}
		s.Raw["verified_bytes"] = verifiedBytes
		s.Metrics["goroutine-leak"] = goroutineLeak(server.Delta, client.Delta)
		return nil
	})
	return []runner.Sample{s}, err
}

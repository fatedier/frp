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
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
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

func TestInternalListenerReservationCapacityAndClose(t *testing.T) {
	ln := NewInternalListener()
	capacity := cap(ln.acceptCh)

	// Reservations count toward capacity alongside queued connections.
	reservations := make([]*InternalListenerReservation, 0, capacity)
	for range capacity {
		res, err := ln.Reserve()
		require.NoError(t, err)
		reservations = append(reservations, res)
	}

	_, err := ln.Reserve()
	require.ErrorIs(t, err, errListenerFull)
	c1, c2 := stdnet.Pipe()
	defer c1.Close()
	defer c2.Close()
	require.ErrorIs(t, ln.TryPutConn(c1), errListenerFull)

	// Canceling one reservation frees exactly one slot; duplicate Cancel is a no-op.
	require.True(t, reservations[0].Cancel())
	require.False(t, reservations[0].Cancel())
	require.ErrorIs(t, reservations[0].Commit(c1), errReservationFinished)
	require.NoError(t, ln.TryPutConn(c1))
	require.ErrorIs(t, ln.TryPutConn(c1), errListenerFull)

	got, err := ln.Accept()
	require.NoError(t, err)
	require.Same(t, c1, got)

	// Committing publishes the connection to Accept; subsequent Cancel is a no-op.
	require.NoError(t, reservations[1].Commit(c2))
	require.False(t, reservations[1].Cancel())
	got, err = ln.Accept()
	require.NoError(t, err)
	require.Same(t, c2, got)

	// Closing before Commit returns net.ErrClosed without panicking under -race.
	var wg sync.WaitGroup
	wg.Go(func() { _ = ln.Close() })
	for _, res := range reservations[2:] {
		wg.Go(func() {
			err := res.Commit(c1)
			if err != nil {
				require.ErrorIs(t, err, stdnet.ErrClosed)
			}
		})
	}
	wg.Wait()
	require.NoError(t, ln.Close())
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

func TestStatsConnPeriodicReportingAndCloseFlush(t *testing.T) {
	now := time.Date(2026, time.May, 8, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	c1, c2 := stdnet.Pipe()
	defer c2.Close()

	type report struct{ read, write int64 }
	var (
		reports  []report
		closeCnt atomic.Int64
	)
	sc := WrapStatsConn(
		c1,
		func(readDelta, writeDelta int64) {
			mu.Lock()
			reports = append(reports, report{read: readDelta, write: writeDelta})
			mu.Unlock()
		},
		WithStatsCloseFunc(func() { closeCnt.Add(1) }),
		withStatsNowFunc(getNow),
	)

	writeAndDrain := func(data string) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			buf := make([]byte, len(data))
			_, err := io.ReadFull(c2, buf)
			done <- err
		}()
		n, err := sc.Write([]byte(data))
		require.NoError(t, err)
		require.Equal(t, len(data), n)
		require.NoError(t, <-done)
	}
	readFromPeer := func(data string) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			_, err := c2.Write([]byte(data))
			done <- err
		}()
		buf := make([]byte, len(data))
		n, err := io.ReadFull(sc, buf)
		require.NoError(t, err)
		require.Equal(t, len(data), n)
		require.NoError(t, <-done)
	}

	// Within the 5s window, I/O is coalesced and not yet reported.
	writeAndDrain("aaaa")
	readFromPeer("bbb")
	advance(4 * time.Second)
	writeAndDrain("cc")
	require.Empty(t, reports)

	// Crossing 5s flushes the accumulated delta once.
	advance(time.Second)
	readFromPeer("dddd")
	require.Equal(t, []report{{read: 7, write: 6}}, reports)

	// Next window (< 5s) does not flush yet.
	advance(3 * time.Second)
	writeAndDrain("eeeee")
	require.Len(t, reports, 1)

	// Crossing the second 5s window reports only the new delta.
	advance(2 * time.Second)
	readFromPeer("ff")
	require.Equal(t, []report{{read: 7, write: 6}, {read: 2, write: 5}}, reports)

	// Trailing bytes within the final window flush on Close; duplicate Close is idempotent.
	writeAndDrain("g")
	require.NoError(t, sc.Close())
	require.NoError(t, sc.Close())
	require.Equal(t, int64(1), closeCnt.Load())
	require.Equal(t, []report{
		{read: 7, write: 6},
		{read: 2, write: 5},
		{read: 0, write: 1},
	}, reports)

	var sumRead, sumWrite int64
	for _, r := range reports {
		sumRead += r.read
		sumWrite += r.write
	}
	require.Equal(t, int64(9), sumRead)
	require.Equal(t, int64(12), sumWrite)
}

func TestStatsConnNonPositiveIntervalReportsOnlyOnClose(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		now := time.Date(2026, time.May, 8, 12, 0, 0, 0, time.UTC)
		c1, c2 := stdnet.Pipe()
		defer c2.Close()

		var (
			calls    int
			gotRead  int64
			gotWrite int64
			closed   int
		)
		sc := WrapStatsConn(
			c1,
			func(readDelta, writeDelta int64) {
				calls++
				gotRead += readDelta
				gotWrite += writeDelta
			},
			WithStatsReportInterval(interval),
			WithStatsCloseFunc(func() { closed++ }),
			withStatsNowFunc(func() time.Time { return now }),
		)

		done := make(chan error, 1)
		go func() {
			buf := make([]byte, 5)
			_, err := io.ReadFull(c2, buf)
			done <- err
		}()
		_, err := sc.Write([]byte("hello"))
		require.NoError(t, err)
		require.NoError(t, <-done)

		now = now.Add(10 * time.Minute)
		require.Zero(t, calls)

		require.NoError(t, sc.Close())
		require.Equal(t, 1, calls)
		require.Equal(t, int64(0), gotRead)
		require.Equal(t, int64(5), gotWrite)
		require.Equal(t, 1, closed)
	}
}

func TestStatsConnConcurrentReadWriteCloseNoRace(t *testing.T) {
	for range 20 {
		c1, c2 := stdnet.Pipe()
		var (
			reportedRead  atomic.Int64
			reportedWrite atomic.Int64
			closeCnt      atomic.Int64
		)
		sc := WrapStatsConn(
			c1,
			func(readDelta, writeDelta int64) {
				reportedRead.Add(readDelta)
				reportedWrite.Add(writeDelta)
			},
			WithStatsReportInterval(time.Millisecond),
			WithStatsCloseFunc(func() { closeCnt.Add(1) }),
		)

		var actualRead, actualWrite atomic.Int64
		var wg sync.WaitGroup
		wg.Add(4)
		// Peer writes and drains until closed.
		go func() {
			defer wg.Done()
			payload := []byte("peer-data")
			for range 100 {
				if _, err := c2.Write(payload); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, c2)
		}()
		// StatsConn concurrent Read, Write, and double Close.
		go func() {
			defer wg.Done()
			buf := make([]byte, 16)
			for {
				n, err := sc.Read(buf)
				actualRead.Add(int64(n))
				if err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			payload := []byte("client-data")
			for i := range 100 {
				n, err := sc.Write(payload)
				actualWrite.Add(int64(n))
				if err != nil {
					return
				}
				if i == 25 {
					wg.Add(2)
					go func() {
						defer wg.Done()
						_ = sc.Close()
					}()
					go func() {
						defer wg.Done()
						_ = sc.Close()
					}()
				}
			}
			_ = sc.Close()
		}()

		wg.Wait()
		_ = sc.Close()
		_ = c2.Close()

		require.Equal(t, int64(1), closeCnt.Load())
		require.Equal(t, actualRead.Load(), reportedRead.Load())
		require.Equal(t, actualWrite.Load(), reportedWrite.Load())
	}
}

func countCoarseClockGoroutines(t *testing.T) int {
	t.Helper()
	var profile bytes.Buffer
	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&profile, 2))
	count := 0
	for stack := range strings.SplitSeq(profile.String(), "\n\n") {
		if strings.Contains(stack, "github.com/fatedier/frp/pkg/util/net.(*CoarseClock).run") {
			count++
		}
	}
	return count
}

func TestCoarseClockAdvancesAndStopsWithoutLeak(t *testing.T) {
	// Nil receiver Stop must be a safe no-op.
	var nilClock *CoarseClock
	nilClock.Stop()

	before := countCoarseClockGoroutines(t)
	clock := NewCoarseClock(5 * time.Millisecond)
	defer clock.Stop()

	require.Eventually(t, func() bool {
		return clock.NowNano() > 0
	}, time.Second, 5*time.Millisecond)

	clock.Stop()
	clock.Stop() // idempotent

	stoppedAt := clock.NowNano()
	require.Positive(t, stoppedAt)
	require.Equal(t, stoppedAt, clock.NowNano())
	require.Equal(t, before, countCoarseClockGoroutines(t))
}

func TestStatsConnWithCoarseClockAndFallback(t *testing.T) {
	t.Run("CoarseClockPeriodicAndCloseFlush", func(t *testing.T) {
		clock := NewCoarseClock(5 * time.Millisecond)
		defer clock.Stop()

		c1, c2 := stdnet.Pipe()
		defer c2.Close()

		var (
			calls         atomic.Int64
			reportedRead  atomic.Int64
			reportedWrite atomic.Int64
			closeCnt      atomic.Int64
		)
		sc := WrapStatsConn(
			c1,
			func(readDelta, writeDelta int64) {
				calls.Add(1)
				reportedRead.Add(readDelta)
				reportedWrite.Add(writeDelta)
			},
			WithStatsCoarseClock(clock),
			WithStatsReportInterval(15*time.Millisecond),
			WithStatsCloseFunc(func() { closeCnt.Add(1) }),
		)

		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			_, _ = io.Copy(io.Discard, c2)
		}()

		var totalWritten int64
		payload := []byte("0123456789")
		require.Eventually(t, func() bool {
			n, err := sc.Write(payload)
			require.NoError(t, err)
			totalWritten += int64(n)
			return calls.Load() >= 1 && reportedWrite.Load() > 0
		}, time.Second, 5*time.Millisecond)

		// Write one more trailing chunk and verify Close flushes the remainder.
		n, err := sc.Write(payload)
		require.NoError(t, err)
		totalWritten += int64(n)

		require.NoError(t, sc.Close())
		<-peerDone
		require.Equal(t, int64(1), closeCnt.Load())
		require.Equal(t, int64(0), reportedRead.Load())
		require.Equal(t, totalWritten, reportedWrite.Load())
	})

	t.Run("NilCoarseClockFallsBackToTimeNow", func(t *testing.T) {
		c1, c2 := stdnet.Pipe()
		defer c2.Close()

		var (
			calls         atomic.Int64
			reportedWrite atomic.Int64
		)
		sc := WrapStatsConn(
			c1,
			func(_, writeDelta int64) {
				calls.Add(1)
				reportedWrite.Add(writeDelta)
			},
			WithStatsCoarseClock(nil),
			WithStatsReportInterval(10*time.Millisecond),
		)

		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			_, _ = io.Copy(io.Discard, c2)
		}()

		var totalWritten int64
		payload := []byte("fallback")
		require.Eventually(t, func() bool {
			n, err := sc.Write(payload)
			require.NoError(t, err)
			totalWritten += int64(n)
			return calls.Load() >= 1
		}, time.Second, 5*time.Millisecond)

		require.NoError(t, sc.Close())
		<-peerDone
		require.Equal(t, totalWritten, reportedWrite.Load())
	})

	t.Run("ConcurrentReadWriteCloseWithCoarseClock", func(t *testing.T) {
		clock := NewCoarseClock(2 * time.Millisecond)
		defer clock.Stop()

		for range 10 {
			c1, c2 := stdnet.Pipe()
			var (
				reportedRead  atomic.Int64
				reportedWrite atomic.Int64
				closeCnt      atomic.Int64
			)
			sc := WrapStatsConn(
				c1,
				func(readDelta, writeDelta int64) {
					reportedRead.Add(readDelta)
					reportedWrite.Add(writeDelta)
				},
				WithStatsCoarseClock(clock),
				WithStatsReportInterval(4*time.Millisecond),
				WithStatsCloseFunc(func() { closeCnt.Add(1) }),
			)

			var actualRead, actualWrite atomic.Int64
			var wg sync.WaitGroup
			wg.Add(4)
			go func() {
				defer wg.Done()
				for range 64 {
					if _, err := c2.Write([]byte("peer")); err != nil {
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				_, _ = io.Copy(io.Discard, c2)
			}()
			go func() {
				defer wg.Done()
				buf := make([]byte, 16)
				for {
					n, err := sc.Read(buf)
					actualRead.Add(int64(n))
					if err != nil {
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				for i := range 64 {
					n, err := sc.Write([]byte("self"))
					actualWrite.Add(int64(n))
					if err != nil {
						return
					}
					if i == 20 {
						go func() { _ = sc.Close() }()
					}
				}
				_ = sc.Close()
			}()

			wg.Wait()
			_ = sc.Close()
			_ = c2.Close()

			require.Equal(t, int64(1), closeCnt.Load())
			require.Equal(t, actualRead.Load(), reportedRead.Load())
			require.Equal(t, actualWrite.Load(), reportedWrite.Load())
		}
	})
}

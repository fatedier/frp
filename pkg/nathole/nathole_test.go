package nathole

import (
	"context"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/ipv4"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/fatedier/frp/pkg/msg"
)

const (
	holeSID     = "test-sid"
	holeKey     = "test-key"
	originalTTL = 47
	probeTTL    = 2
)

func newHoleConn(t *testing.T) *net.UDPConn {
	t.Helper()
	conn := listenTestUDP4(t)
	require.NoError(t, ipv4.NewConn(conn).SetTTL(originalTTL))
	return conn
}

func requireUsableHoleConn(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	ttl, err := ipv4.NewConn(conn).TTL()
	require.NoError(t, err)
	require.Equal(t, originalTTL, ttl)

	// Bound the round trip without replacing either deadline left by MakeHole.
	timer := time.AfterFunc(time.Second, func() { _ = conn.Close() })
	defer timer.Stop()
	_, err = conn.WriteTo([]byte("reuse"), conn.LocalAddr())
	require.NoError(t, err)
	buf := make([]byte, 32)
	n, _, err := conn.ReadFromUDP(buf)
	require.NoError(t, err)
	require.Equal(t, "reuse", string(buf[:n]))
}

func newHolePeer(t *testing.T) *ipv4.PacketConn {
	t.Helper()
	peer := ipv4.NewPacketConn(listenTestUDP4(t))
	if err := peer.SetControlMessage(ipv4.FlagTTL, true); err != nil {
		t.Logf("packet TTL unavailable: %v", err)
	}
	return peer
}

func readHoleSID(t *testing.T, peer *ipv4.PacketConn, wantTTL int) (msg.NatHoleSid, net.Addr) {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 1024)
	n, cm, addr, err := peer.ReadFrom(buf)
	require.NoError(t, err)
	if cm != nil && cm.TTL > 0 {
		require.Equal(t, wantTTL, cm.TTL)
	} else {
		t.Log("received packet without TTL metadata")
	}
	var m msg.NatHoleSid
	require.NoError(t, DecodeMessageInto(buf[:n], []byte(holeKey), &m))
	require.Equal(t, holeSID, m.Sid)
	return m, addr
}

func requireProbesStopped(t *testing.T, peer *ipv4.PacketConn) {
	t.Helper()
	// A loopback marker separates probes already queued at return from later sends.
	_, err := peer.WriteTo([]byte("end"), nil, peer.LocalAddr())
	require.NoError(t, err)
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 1024)
	for {
		n, _, _, err := peer.ReadFrom(buf)
		require.NoError(t, err)
		if string(buf[:n]) == "end" {
			break
		}
	}
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	_, _, _, err = peer.ReadFrom(buf)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
}

func TestMakeHoleSocketOwnershipAndRandomProbes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extra  int
		winner int // -1 for failure
		cancel bool
	}{
		{"single success", 0, 0, false},
		{"original wins", 2, 0, false},
		{"random wins", 2, 1, false},
		{"single timeout", 0, -1, false},
		{"multi timeout", 2, -1, false},
		{"single cancel", 0, -1, true},
		{"multi cancel", 2, -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, randomPeer := newHolePeer(t), newHolePeer(t)
			conns := make([]*net.UDPConn, 1+tc.extra)
			for i := range conns {
				conns[i] = newHoleConn(t)
			}
			// Direct the random probes to a separate observable loopback port.
			oldListen, oldPort := listenRandomUDP, nextRandomPort
			t.Cleanup(func() { listenRandomUDP, nextRandomPort = oldListen, oldPort })
			created := 0
			listenRandomUDP = func() (*net.UDPConn, error) {
				created++
				return conns[created], nil
			}
			nextRandomPort = func(sets.Set[int]) int {
				return randomPeer.LocalAddr().(*net.UDPAddr).Port
			}

			timeout := 150 * time.Millisecond
			if tc.cancel {
				timeout = 3 * time.Second
			}
			m := &msg.NatHoleResp{
				Sid:            holeSID,
				CandidateAddrs: []string{peer.LocalAddr().String()},
				DetectBehavior: msg.NatHoleDetectBehavior{
					Role:              DetectRoleReceiver,
					ListenRandomPorts: tc.extra,
					SendRandomPorts:   1000,
					TTL:               probeTTL,
					ReadTimeoutMs:     int(timeout.Milliseconds()),
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			var winner *net.UDPConn
			var remote *net.UDPAddr
			var holeErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				winner, remote, holeErr = MakeHole(ctx, conns[0], m, []byte(holeKey))
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			for _, conn := range conns {
				probe, from := readHoleSID(t, peer, probeTTL)
				require.False(t, probe.Response)
				require.Equal(t, conn.LocalAddr(), from)
			}
			pending := sets.New[string]()
			for _, conn := range conns {
				pending.Insert(conn.LocalAddr().String())
			}
			for pending.Len() > 0 {
				probe, from := readHoleSID(t, randomPeer, probeTTL)
				require.False(t, probe.Response)
				pending.Delete(from.String())
			}

			start := time.Now()
			if tc.cancel {
				cancel()
			} else if tc.winner >= 0 {
				request, err := EncodeMessage(&msg.NatHoleSid{Sid: holeSID, TransactionID: "request"}, []byte(holeKey))
				require.NoError(t, err)
				_, err = peer.WriteTo(request, nil, conns[tc.winner].LocalAddr())
				require.NoError(t, err)
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("MakeHole failed to stop promptly")
			}
			requireProbesStopped(t, randomPeer)
			require.Equal(t, tc.extra, created)
			retained := conns[0]
			if tc.winner >= 0 {
				require.NoError(t, holeErr)
				retained = conns[tc.winner]
				require.Same(t, retained, winner)
				require.Equal(t, peer.LocalAddr(), remote)
				reply, from := readHoleSID(t, peer, originalTTL)
				require.True(t, reply.Response)
				require.Equal(t, "request", reply.TransactionID)
				require.Equal(t, winner.LocalAddr(), from)
			} else {
				require.Error(t, holeErr)
				require.Nil(t, winner)
				require.Nil(t, remote)
				if tc.cancel {
					require.Less(t, time.Since(start), 500*time.Millisecond)
					if tc.extra == 0 {
						require.ErrorIs(t, holeErr, context.Canceled)
					}
				} else {
					require.ErrorContains(t, holeErr, "timeout")
				}
			}
			for _, conn := range conns {
				if conn != retained {
					require.ErrorIs(t, conn.SetReadDeadline(time.Time{}), net.ErrClosed)
				}
			}
			if tc.winner >= 0 {
				time.Sleep(time.Until(start.Add(timeout + 10*time.Millisecond)))
			}
			requireUsableHoleConn(t, retained)
		})
	}
}

func TestMakeHoleExpiresWritesBeforeWaiting(t *testing.T) {
	conn, random, peer := newHoleConn(t), newHoleConn(t), listenTestUDP4(t)
	oldListen, oldPort := listenRandomUDP, nextRandomPort
	t.Cleanup(func() { listenRandomUDP, nextRandomPort = oldListen, oldPort })
	listenRandomUDP = func() (*net.UDPConn, error) { return random, nil }
	m := &msg.NatHoleResp{
		Sid:            holeSID,
		CandidateAddrs: []string{peer.LocalAddr().String()},
		DetectBehavior: msg.NatHoleDetectBehavior{
			Role:              DetectRoleReceiver,
			ListenRandomPorts: 1,
			SendRandomPorts:   1,
		},
	}
	synctest.Test(t, func(t *testing.T) {
		// Hold both senders so cleanup cannot finish its Wait until we release them.
		started, release := make(chan struct{}, 2), make(chan struct{})
		nextRandomPort = func(sets.Set[int]) int {
			started <- struct{}{}
			<-release
			return 0
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, _, err := MakeHole(ctx, conn, m, []byte(holeKey))
			done <- err
		}()
		<-started
		<-started

		addr := peer.LocalAddr().(*net.UDPAddr)
		var ttl int
		var ttlErr, connErr, randomErr error
		withConnTTL(ctx, conn, probeTTL, func() {
			cancel()
			synctest.Wait()
			ttl, ttlErr = ipv4.NewConn(conn).TTL()
			_, connErr = conn.WriteToUDP([]byte("late probe"), addr)
			_, randomErr = random.WriteToUDP([]byte("late reply"), addr)
		})
		close(release)
		require.Error(t, <-done)
		require.NoError(t, ttlErr)
		require.Equal(t, probeTTL, ttl)
		require.ErrorIs(t, connErr, os.ErrDeadlineExceeded)
		require.ErrorIs(t, randomErr, os.ErrDeadlineExceeded)
	})
	requireUsableHoleConn(t, conn)
}

func TestMakeHoleCancelDuringSocketCreation(t *testing.T) {
	oldListen := listenRandomUDP
	t.Cleanup(func() { listenRandomUDP = oldListen })
	for _, before := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		conn, random := newHoleConn(t), newHoleConn(t)
		require.NoError(t, conn.SetDeadline(time.Now()))
		calls := 0
		listenRandomUDP = func() (*net.UDPConn, error) {
			calls++
			cancel()
			return random, nil
		}
		if before {
			cancel()
		}
		m := &msg.NatHoleResp{DetectBehavior: msg.NatHoleDetectBehavior{ListenRandomPorts: 10}}
		winner, _, err := MakeHole(ctx, conn, m, []byte(holeKey))
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, winner)
		if before {
			require.Zero(t, calls)
		} else {
			require.Equal(t, 1, calls)
			require.ErrorIs(t, random.SetReadDeadline(time.Time{}), net.ErrClosed)
		}
		requireUsableHoleConn(t, conn)
	}
}

func TestWaitDetectMessageFixedDeadline(t *testing.T) {
	conn, peer := newHoleConn(t), listenTestUDP4(t)
	wrong, err := EncodeMessage(&msg.NatHoleSid{Sid: "wrong", Response: true}, []byte(holeKey))
	require.NoError(t, err)
	unexpected, err := EncodeMessage(&msg.NatHoleSid{Sid: holeSID}, []byte(holeKey))
	require.NoError(t, err)
	packets := [][]byte{[]byte("junk"), wrong, unexpected}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for i := 0; ; i++ {
			if _, err := peer.WriteTo(packets[i%len(packets)], conn.LocalAddr()); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	const timeout = 90 * time.Millisecond
	start := time.Now()
	addr, err := waitDetectMessage(ctx, conn, holeSID, []byte(holeKey), timeout, DetectRoleSender, nil)
	elapsed := time.Since(start)
	cancel()
	<-done
	require.Nil(t, addr)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.GreaterOrEqual(t, elapsed, timeout-10*time.Millisecond)
	require.Less(t, elapsed, 400*time.Millisecond)
}

func TestMakeHoleSynchronousTTL(t *testing.T) {
	conn, peer := newHoleConn(t), newHolePeer(t)
	port := peer.LocalAddr().(*net.UDPAddr).Port
	m := &msg.NatHoleResp{
		Sid:            holeSID,
		CandidateAddrs: []string{peer.LocalAddr().String()},
		DetectBehavior: msg.NatHoleDetectBehavior{
			Role:           DetectRoleSender,
			TTL:            probeTTL,
			CandidatePorts: []msg.PortsRange{{From: port, To: port}},
			ReadTimeoutMs:  100,
		},
	}
	response, err := EncodeMessage(&msg.NatHoleSid{Sid: holeSID, Response: true}, []byte(holeKey))
	require.NoError(t, err)
	_, err = peer.WriteTo(response, nil, conn.LocalAddr())
	require.NoError(t, err)
	winner, _, err := MakeHole(t.Context(), conn, m, []byte(holeKey))
	require.NoError(t, err)
	require.Same(t, conn, winner)
	direct, _ := readHoleSID(t, peer, probeTTL)
	ranged, _ := readHoleSID(t, peer, probeTTL)
	require.False(t, direct.Response)
	require.False(t, ranged.Response)
	require.Equal(t, direct.TransactionID, ranged.TransactionID)
	requireUsableHoleConn(t, winner)
}

func TestMakeHoleNoTargets(t *testing.T) {
	conn := newHoleConn(t)
	m := &msg.NatHoleResp{
		DetectBehavior: msg.NatHoleDetectBehavior{
			Role:           DetectRoleReceiver,
			TTL:            probeTTL,
			CandidatePorts: []msg.PortsRange{{From: 1234, To: 1235}},
			ReadTimeoutMs:  30,
		},
	}
	_, _, err := MakeHole(t.Context(), conn, m, []byte(holeKey))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	requireUsableHoleConn(t, conn)
}

func TestProbeSleepCancellation(t *testing.T) {
	t.Run("sender delay", func(t *testing.T) {
		conn := newHoleConn(t)
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()
			m := &msg.NatHoleResp{DetectBehavior: msg.NatHoleDetectBehavior{Role: DetectRoleSender, SendDelayMs: 1000}}
			start := time.Now()
			_, _, err := MakeHole(ctx, conn, m, []byte(holeKey))
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, time.Millisecond, time.Since(start))
		})
		requireUsableHoleConn(t, conn)
	})
	t.Run("range", func(t *testing.T) {
		conn, peer := newHoleConn(t), newHolePeer(t)
		port := peer.LocalAddr().(*net.UDPAddr).Port
		m := &msg.NatHoleResp{
			Sid:            holeSID,
			CandidateAddrs: []string{peer.LocalAddr().String()},
			DetectBehavior: msg.NatHoleDetectBehavior{
				Role:           DetectRoleReceiver,
				TTL:            probeTTL,
				CandidatePorts: []msg.PortsRange{{From: port, To: port}, {From: port, To: port}},
			},
		}
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, err := MakeHole(ctx, conn, m, []byte(holeKey))
				done <- err
			}()
			// Pause between two sends in the same low-TTL batch.
			synctest.Wait()
			ttl, err := ipv4.NewConn(conn).TTL()
			require.NoError(t, err)
			require.Equal(t, probeTTL, ttl)
			start := time.Now()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Zero(t, time.Since(start))
		})
		requireUsableHoleConn(t, conn)
	})
	t.Run("random", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()
			sends := 0
			start := time.Now()
			sendSidMessageToRandomPorts(ctx, []string{"127.0.0.1"}, 10, func(string) { sends++ })
			require.Equal(t, 1, sends)
			require.Equal(t, time.Millisecond, time.Since(start))
		})
	})
}

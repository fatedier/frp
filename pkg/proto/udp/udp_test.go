package udp

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/msg"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

func TestUdpPacket(t *testing.T) {
	require := require.New(t)

	buf := []byte("hello world")
	udpMsg := NewUDPPacket(buf, nil, nil)

	newBuf, err := GetContent(udpMsg)
	require.NoError(err)
	require.EqualValues(buf, newBuf)
}

func TestForwardUserConnReturnsWhenSendChannelIsClosed(t *testing.T) {
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	readCh := make(chan *msg.UDPPacket)
	sendCh := make(chan *msg.UDPPacket)
	close(sendCh)
	t.Cleanup(func() { close(readCh) })

	done := make(chan struct{})
	go func() {
		ForwardUserConn(listener, readCh, sendCh, 1500)
		close(done)
	}()

	sender, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sender.Close() })

	_, err = sender.Write([]byte("trigger"))
	require.NoError(t, err)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ForwardUserConn did not return after sending to a closed channel")
	}
}

func TestForwarderSessionKey(t *testing.T) {
	v4 := net.IP{127, 0, 0, 1}
	mapped := net.ParseIP("::ffff:127.0.0.1")
	v6 := net.ParseIP("fe80::1")
	valid := []*net.UDPAddr{
		{IP: v4, Port: 80},
		{IP: mapped, Port: 80},
		{IP: v4, Port: 81},
		{IP: v6, Port: 80},
		{IP: v6, Port: 80, Zone: "en0"},
		{IP: v6, Port: 80, Zone: "en1"},
		{IP: v4, Port: 80, Zone: "en0"},
		{IP: mapped, Port: 80, Zone: "en0"},
		{IP: mapped, Port: 80, Zone: "en1"},
		{IP: net.IPv6zero, Port: 0},
	}
	require.True(t, valid[0].AddrPort().Addr().Is4())
	require.True(t, valid[1].AddrPort().Addr().Is4In6())
	require.Equal(t, "en0", valid[4].AddrPort().Addr().Zone())
	require.Empty(t, valid[6].AddrPort().Addr().Zone())
	for _, a := range valid {
		key := sessionKey(a)
		require.True(t, key.IsValid())
		require.Equal(t, a.Zone, key.Addr().Zone())
		for _, b := range valid {
			require.Equal(t, a.String() == b.String(), key == sessionKey(b), "%s vs %s", a, b)
		}
	}

	// Invalid IP slices can still have a nonzero port. A bad port wraps to uint16.
	var nilAddr *net.UDPAddr
	require.Equal(t, netip.AddrPort{}, nilAddr.AddrPort())
	require.Equal(t, uint16(80), (&net.UDPAddr{Port: 80}).AddrPort().Port())
	f := &forwarder{sessions: make(map[netip.AddrPort]*udpSession)}
	for _, addr := range []*net.UDPAddr{
		nil,
		{},
		{IP: net.IP{}, Port: 80},
		{IP: net.IP{1, 2, 3}, Port: 80},
		{IP: make(net.IP, 17), Port: 80},
		{IP: v4, Port: -1},
		{IP: v4, Port: 65536},
	} {
		require.False(t, sessionKey(addr).IsValid())
		f.forward(&msg.UDPPacket{RemoteAddr: addr})
	}
	require.Empty(t, f.sessions)
}

func TestForwarderSessionLimit(t *testing.T) {
	require.Equal(t, 16384, defaultMaxSessions)
	f := &forwarder{sessions: make(map[netip.AddrPort]*udpSession)}
	require.Equal(t, defaultMaxSessions, f.sessionLimit())
	f.maxSessions = -1
	require.Equal(t, defaultMaxSessions, f.sessionLimit())
	f.maxSessions = 2
	require.Equal(t, 2, f.sessionLimit())
}

func sessionPacket(port int) *msg.UDPPacket {
	return &msg.UDPPacket{
		RemoteAddr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: port},
		Content:    []byte("packet"),
	}
}

func newTestForwarder(t *testing.T, limit int) (*forwarder, <-chan net.Conn) {
	peers := make(chan net.Conn, 1)
	f := &forwarder{
		dstAddr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53},
		bufSize: 64, maxSessions: limit, sessions: make(map[netip.AddrPort]*udpSession),
		dial: func(*net.UDPAddr) (net.Conn, error) {
			conn, peer := net.Pipe()
			t.Cleanup(func() { _ = peer.Close() })
			peers <- peer
			return conn, nil
		},
	}
	return f, peers
}

func requireUnreplied(t *testing.T, f *forwarder, want ...*udpSession) {
	t.Helper()
	f.mu.RLock()
	defer f.mu.RUnlock()
	var prev *udpSession
	s := f.unrepliedHead
	for _, expected := range want {
		require.Same(t, expected, s)
		require.Same(t, s, f.sessions[s.key])
		require.True(t, s.inUnreplied)
		require.False(t, s.replied.Load())
		require.Same(t, prev, s.unrepliedPrev)
		prev, s = s, s.unrepliedNext
	}
	require.Nil(t, s)
	require.Same(t, prev, f.unrepliedTail)
}

func requireDetached(t *testing.T, s *udpSession) {
	t.Helper()
	require.False(t, s.inUnreplied)
	require.Nil(t, s.unrepliedPrev)
	require.Nil(t, s.unrepliedNext)
}

func TestForwarderEvictsOldestUnreplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, peers := newTestForwarder(t, 3)
		defer f.close()
		open := func(port int) (*udpSession, net.Conn) {
			t.Helper()
			addr := sessionPacket(port).RemoteAddr
			s, first := f.openSession(sessionKey(addr), addr)
			require.True(t, first)
			require.Equal(t, sessionKey(addr), s.key)
			return s, <-peers
		}
		a, peerA := open(1)
		b, _ := open(2)
		c, peerC := open(3)
		// Another packet from the oldest source must not change FIFO order.
		go f.forward(sessionPacket(1))
		_, err := peerA.Read(make([]byte, 64))
		require.NoError(t, err)
		synctest.Wait()
		requireUnreplied(t, f, a, b, c)

		d, _ := open(4)
		require.ErrorIs(t, a.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
		requireDetached(t, a)
		requireUnreplied(t, f, b, c, d)

		// The first reply unlinks a middle entry and protects it from eviction.
		_, err = peerC.Write([]byte("reply"))
		require.NoError(t, err)
		synctest.Wait()
		require.True(t, c.replied.Load())
		requireDetached(t, c)
		requireUnreplied(t, f, b, d)
		e, _ := open(5)
		require.ErrorIs(t, b.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
		requireUnreplied(t, f, d, e)
		g, _ := open(6)
		require.ErrorIs(t, d.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
		requireUnreplied(t, f, e, g)
		synctest.Wait()
		require.Len(t, f.sessions, 3)
		require.Same(t, c, f.sessions[c.key])
		require.NoError(t, c.conn.SetDeadline(time.Time{}))

		f.close()
		require.Nil(t, f.sessions)
		requireUnreplied(t, f)
		for _, s := range []*udpSession{a, b, c, d, e, g} {
			requireDetached(t, s)
			require.ErrorIs(t, s.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
		}
	})
}

func TestForwarderSkipsQueuedReplies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allReplied bool
	}{
		{"evict-next", false},
		{"drop-new", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, peers := newTestForwarder(t, 2)
				defer f.close()
				open := func(port int) *udpSession {
					t.Helper()
					addr := sessionPacket(port).RemoteAddr
					s, first := f.openSession(sessionKey(addr), addr)
					require.True(t, first)
					<-peers
					return s
				}
				a, b := open(1), open(2)
				requireUnreplied(t, f, a, b)
				// Model readReplies after the CAS but before it acquires f.mu.
				a.replied.Store(true)
				b.replied.Store(tc.allReplied)

				addr := sessionPacket(3).RemoteAddr
				s, first := f.openSession(sessionKey(addr), addr)
				peer := <-peers
				synctest.Wait()
				require.Len(t, f.sessions, 2)
				require.Same(t, a, f.sessions[a.key])
				require.NoError(t, a.conn.SetDeadline(time.Time{}))
				requireDetached(t, a)
				requireDetached(t, b)
				if tc.allReplied {
					require.Nil(t, s)
					require.False(t, first)
					require.ErrorIs(t, peer.SetDeadline(time.Now()), io.ErrClosedPipe)
					require.Same(t, b, f.sessions[b.key])
					require.NoError(t, b.conn.SetDeadline(time.Time{}))
					requireUnreplied(t, f)
					return
				}
				require.True(t, first)
				require.NotContains(t, f.sessions, b.key)
				require.ErrorIs(t, b.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
				requireUnreplied(t, f, s)
			})
		})
	}
}

func TestForwarderDropsWhenAllReplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, peers := newTestForwarder(t, 1)
		defer f.close()
		resume := make(chan struct{})
		dial := f.dial
		dials := 0
		f.dial = func(addr *net.UDPAddr) (net.Conn, error) {
			dials++
			conn, err := dial(addr)
			if dials == 1 {
				<-resume
			}
			return conn, err
		}
		var dropped *udpSession
		var first bool
		go func() {
			addr := sessionPacket(1).RemoteAddr
			dropped, first = f.openSession(sessionKey(addr), addr)
		}()
		slow := <-peers
		synctest.Wait()

		// Fill the table and receive a reply before the first dial returns.
		p := sessionPacket(2)
		go f.forward(p)
		peer := <-peers
		_, err := peer.Read(make([]byte, 64))
		require.NoError(t, err)
		_, err = peer.Write([]byte("reply"))
		require.NoError(t, err)
		synctest.Wait()
		requireUnreplied(t, f)
		close(resume)
		synctest.Wait()
		require.Nil(t, dropped)
		require.False(t, first)
		require.ErrorIs(t, slow.SetDeadline(time.Now()), io.ErrClosedPipe)
		require.Len(t, f.sessions, 1)
		require.True(t, f.sessions[sessionKey(p.RemoteAddr)].replied.Load())

		f.forward(sessionPacket(3))
		require.Equal(t, 2, dials)
		go f.forward(p)
		_, err = peer.Read(make([]byte, 64))
		require.NoError(t, err)
	})
}

func TestForwarderProxyProtocolEvictionAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, peers := newTestForwarder(t, 2)
		defer f.close()
		f.proxyProtocolVersion = "v2"
		var sends sync.WaitGroup
		blockWrites := func(port int) (*udpSession, net.Conn) {
			t.Helper()
			p := sessionPacket(port)
			// Leave the header write blocked on the pipe and the next sender on ready.
			sends.Go(func() { f.forward(p) })
			peer := <-peers
			synctest.Wait()
			s := f.sessions[sessionKey(p.RemoteAddr)]
			require.NotNil(t, s.ready)
			sends.Go(func() { f.forward(p) })
			synctest.Wait()
			select {
			case <-s.ready:
				t.Fatal("first write completed before the pipe was closed")
			default:
			}
			return s, peer
		}
		evicted, _ := blockWrites(1)
		active, peer := blockWrites(2)
		// Reply to the header packet while the second write is still pending.
		_, err := peer.Read(make([]byte, 64))
		require.NoError(t, err)
		_, err = peer.Write([]byte("reply"))
		require.NoError(t, err)
		current, _ := blockWrites(3)
		require.True(t, active.replied.Load())
		require.Same(t, active, f.sessions[active.key])
		requireUnreplied(t, f, current)
		requireDetached(t, evicted)
		require.ErrorIs(t, evicted.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
		f.close()
		sends.Wait()
		for _, s := range []*udpSession{evicted, active, current} {
			<-s.ready
			requireDetached(t, s)
			require.ErrorIs(t, s.conn.SetDeadline(time.Now()), io.ErrClosedPipe)
		}
	})
}

type sessionTestConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
}

func (c *sessionTestConn) SetReadDeadline(d time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, d)
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(d)
}

func TestForwarderDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		defer peer.Close()
		conn := &sessionTestConn{Conn: raw}
		replies := make(chan msg.Message, 1)
		f := &forwarder{
			bufSize: 64, sendCh: replies, sessions: make(map[netip.AddrPort]*udpSession),
			dial: func(*net.UDPAddr) (net.Conn, error) { return conn, nil },
		}
		defer f.close()
		p := &msg.UDPPacket{RemoteAddr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, Content: []byte("a")}
		write := func() {
			go f.forward(p)
			_, err := peer.Read(make([]byte, 1))
			require.NoError(t, err)
			synctest.Wait()
		}
		reply := func() {
			_, err := peer.Write(p.Content)
			require.NoError(t, err)
			require.Equal(t, p, <-replies)
			synctest.Wait()
		}
		start := time.Now()
		write()
		time.Sleep(4 * time.Second)
		// An existing session must be usable with another read lock held.
		f.mu.RLock()
		write()
		f.mu.RUnlock()
		reply()
		require.Equal(t, []time.Time{start.Add(30 * time.Second)}, conn.deadlines)

		time.Sleep(time.Second)
		// A later reply must not need the write lock.
		f.mu.RLock()
		reply()
		f.mu.RUnlock()
		time.Sleep(5 * time.Second)
		write()
		require.Equal(t, []time.Time{
			start.Add(30 * time.Second), start.Add(35 * time.Second), start.Add(40 * time.Second),
		}, conn.deadlines)

		// Race both directions at the boundary. Only one may reset the timer.
		for range 16 {
			time.Sleep(5 * time.Second)
			go f.forward(p)
			_, err := peer.Write(p.Content)
			require.NoError(t, err)
			_, err = peer.Read(make([]byte, 1))
			require.NoError(t, err)
			<-replies
			synctest.Wait()
		}
		require.Len(t, conn.deadlines, 19)
		require.Equal(t, time.Now().Add(30*time.Second), conn.deadlines[18])
		time.Sleep(30 * time.Second)
		f.writers.Wait()
		require.Empty(t, f.sessions)
	})
}

func TestForwarderConcurrentDial(t *testing.T) {
	for _, tc := range []struct {
		name        string
		closeOnDial bool
	}{
		{"duplicate", false},
		{"shutdown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer dst.Close()
			require.NoError(t, dst.SetDeadline(time.Now().Add(3*time.Second)))
			dialed := make(chan *net.UDPConn, 2)
			resume := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			replies := make(chan msg.Message, 2)
			f := &forwarder{
				dstAddr: dst.LocalAddr().(*net.UDPAddr), proxyProtocolVersion: "v2",
				sendCh: replies, bufSize: 64, maxSessions: 1, sessions: make(map[netip.AddrPort]*udpSession),
				dial: func(addr *net.UDPAddr) (net.Conn, error) {
					conn, err := net.DialUDP("udp", nil, addr)
					dialed <- conn
					<-resume
					return conn, err
				},
			}
			defer f.close()
			remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
			packet := &msg.UDPPacket{RemoteAddr: remote, Content: []byte("packet")}
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() { f.forward(packet) })
			}
			var conns [2]*net.UDPConn
			for i := range conns {
				select {
				case conn := <-dialed:
					require.NotNil(t, conn)
					conns[i] = conn
				case <-time.After(3 * time.Second):
					t.Fatal("concurrent dials blocked on the map lock")
				}
			}
			if tc.closeOnDial {
				f.close()
			}
			unblock()
			wg.Wait()

			if !tc.closeOnDial {
				require.Len(t, f.sessions, 1)
				winner := f.sessions[sessionKey(remote)].conn
				header, err := netpkg.BuildProxyProtocolHeader(remote, f.dstAddr, "v2")
				require.NoError(t, err)
				for _, want := range [][]byte{append(header, packet.Content...), packet.Content} {
					buf := make([]byte, 512)
					n, src, err := dst.ReadFromUDP(buf)
					require.NoError(t, err)
					require.Equal(t, winner.LocalAddr().String(), src.String())
					require.Equal(t, want, buf[:n])
				}
				for _, c := range conns {
					if c != winner {
						require.ErrorIs(t, c.SetReadDeadline(time.Now()), net.ErrClosed)
					}
				}
				_, err = dst.WriteToUDP(packet.Content, winner.LocalAddr().(*net.UDPAddr))
				require.NoError(t, err)
				select {
				case reply := <-replies:
					require.Equal(t, packet, reply)
				case <-time.After(3 * time.Second):
					t.Fatal("missing reply from winning session")
				}
				f.close()
			}
			require.Nil(t, f.sessions)
			for _, c := range conns {
				require.ErrorIs(t, c.SetReadDeadline(time.Now()), net.ErrClosed)
			}
		})
	}
}

func TestForwarderSessionExit(t *testing.T) {
	for _, mode := range []string{"replacement", "remove", "write-error", "closed-output"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				replies := make(chan msg.Message)
				f := &forwarder{
					bufSize: 64, sendCh: replies, maxSessions: 1, sessions: make(map[netip.AddrPort]*udpSession),
					dial: func(*net.UDPAddr) (net.Conn, error) { return conn, nil },
				}
				defer f.close()
				addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
				key := sessionKey(addr)
				s, first := f.openSession(key, addr)
				require.True(t, first)
				requireUnreplied(t, f, s)
				switch mode {
				case "replacement":
					next, other := net.Pipe()
					defer other.Close()
					replacement := &udpSession{key: key, conn: next}
					f.mu.Lock()
					f.sessions[key] = replacement
					f.addUnreplied(replacement)
					f.mu.Unlock()
					peer.Close()
					f.writers.Wait()
					require.Same(t, replacement, f.sessions[key])
					requireDetached(t, s)
					requireUnreplied(t, f, replacement)
					f.close()
					requireDetached(t, replacement)
					requireUnreplied(t, f)
					return
				case "remove":
					f.removeSession(key, s)
				case "write-error":
					require.NoError(t, conn.SetWriteDeadline(time.Now()))
					f.forward(&msg.UDPPacket{RemoteAddr: addr, Content: []byte("x")})
				case "closed-output":
					close(replies)
					_, err := peer.Write([]byte("x"))
					require.NoError(t, err)
				}
				synctest.Wait()
				require.Empty(t, f.sessions)
				requireDetached(t, s)
				requireUnreplied(t, f)
				f.writers.Wait()
			})
		})
	}
}

type discardSessionConn struct{ net.Conn }

func (discardSessionConn) Write(b []byte) (int, error)     { return len(b), nil }
func (discardSessionConn) SetReadDeadline(time.Time) error { return nil }

func BenchmarkForwarderSession(b *testing.B) {
	packet := &msg.UDPPacket{
		RemoteAddr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234},
		Content:    make([]byte, 64),
	}
	s := &udpSession{conn: discardSessionConn{}, start: time.Now()}
	f := &forwarder{sessions: map[netip.AddrPort]*udpSession{sessionKey(packet.RemoteAddr): s}}
	b.ReportAllocs()
	for b.Loop() {
		f.forward(packet)
	}
}

func TestForwarderQueueConcurrentClients(t *testing.T) {
	dst, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer dst.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	require.NoError(t, dst.SetDeadline(deadline))

	const clients = 8
	readQ, sendQ := NewPacketQueue(clients), NewPacketQueue(clients)
	ForwarderQueue(dst.LocalAddr().(*net.UDPAddr), readQ, sendQ, 64, "")
	defer readQ.Close()
	var wg sync.WaitGroup
	remote := func(i byte) *net.UDPAddr {
		return &net.UDPAddr{IP: net.IP{192, 0, 2, i}, Port: 1000 + int(i)}
	}
	for i := range byte(clients) {
		wg.Go(func() {
			if !readQ.TryPush([]byte{i}, nil, remote(i)) {
				t.Error("unexpected drop")
			}
		})
	}
	wg.Wait()
	// Hold all replies until the forwarder has consumed the request slots.
	var sources [clients]*net.UDPAddr
	for range clients {
		var buf [1]byte
		_, src, err := dst.ReadFromUDP(buf[:])
		require.NoError(t, err)
		sources[buf[0]] = src
	}
	for i, src := range sources {
		require.NotNil(t, src)
		_, err := dst.WriteToUDP([]byte{byte(i)}, src)
		require.NoError(t, err)
	}
	for range clients {
		ok, err := sendQ.Consume(ctx.Done(), func(pkt *msg.UDPPacket) error {
			i := pkt.Content[0]
			require.NotNil(t, sources[i])
			sources[i] = nil
			require.Equal(t, remote(i), pkt.RemoteAddr)
			return nil
		})
		require.NoError(t, err)
		require.True(t, ok)
	}
}

func TestForwarderQueueSlotReuseAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		readQ, _ := singleSlotQueue()
		sendQ := NewPacketQueue(2)
		f := newForwarder(nil, 64, "")
		f.sendQ = sendQ
		f.dial = func(*net.UDPAddr) (net.Conn, error) { return conn, nil }
		defer f.close()

		first := netip.MustParseAddrPort("[fe80::1%en0]:1234")
		require.True(t, readQ.TryPushAddrPort(nil, first))
		readQ.Consume(nil, func(pkt *msg.UDPPacket) error {
			_, opened := f.openSession(first, pkt.RemoteAddr)
			require.True(t, opened)
			return nil
		})
		// Overwrite both the address and its IP array before the first reply.
		require.True(t, readQ.TryPushAddrPort(nil, netip.MustParseAddrPort("[fe80::2%en1]:5678")))
		defer readQ.Drain()
		_, err := peer.Write([]byte("reply"))
		require.NoError(t, err)
		sendQ.Consume(nil, func(pkt *msg.UDPPacket) error {
			require.Equal(t, first, pkt.RemoteAddr.AddrPort())
			return nil
		})
		_, err = peer.Write([]byte("queued"))
		require.NoError(t, err)
		synctest.Wait()
		require.Len(t, sendQ.ch, 1)
		_, err = peer.Write([]byte("late"))
		require.NoError(t, err)
		f.close()
		require.Empty(t, sendQ.ch)
		require.Nil(t, f.sessions)
		_, err = peer.Write([]byte("after shutdown"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
	})
}

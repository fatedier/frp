package udp

import (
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
		reply()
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
				sendCh: replies, bufSize: 64, sessions: make(map[netip.AddrPort]*udpSession),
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
	for _, mode := range []string{"replacement", "write-error", "closed-output"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				replies := make(chan msg.Message)
				f := &forwarder{
					bufSize: 64, sendCh: replies, sessions: make(map[netip.AddrPort]*udpSession),
					dial: func(*net.UDPAddr) (net.Conn, error) { return conn, nil },
				}
				defer f.close()
				addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
				key := sessionKey(addr)
				_, first := f.openSession(key, addr)
				require.True(t, first)
				switch mode {
				case "replacement":
					next, other := net.Pipe()
					defer other.Close()
					replacement := &udpSession{conn: next}
					f.mu.Lock()
					f.sessions[key] = replacement
					f.mu.Unlock()
					peer.Close()
					f.writers.Wait()
					require.Same(t, replacement, f.sessions[key])
					return
				case "write-error":
					require.NoError(t, conn.SetWriteDeadline(time.Now()))
					f.forward(&msg.UDPPacket{RemoteAddr: addr, Content: []byte("x")})
				case "closed-output":
					close(replies)
					_, err := peer.Write([]byte("x"))
					require.NoError(t, err)
				}
				f.writers.Wait()
				require.Empty(t, f.sessions)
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

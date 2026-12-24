package server

import (
	"crypto/tls"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
)

type connQueueListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *connQueueListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *connQueueListener) Close() error   { return nil }
func (l *connQueueListener) Addr() net.Addr { return &net.TCPAddr{} }

// A connection that never sends its first byte must not delay the next one.
func TestHandleListenerSilentConnDoesNotBlockAccept(t *testing.T) {
	cfg := &v1.ServerConfig{BindAddr: "127.0.0.1", ProxyBindAddr: "127.0.0.1"}
	require.NoError(t, cfg.Complete())
	cfg.BindPort = 0
	cfg.Transport.TLS.Force = true
	svr, err := NewService(cfg)
	require.NoError(t, err)
	defer svr.Close()

	ln := &connQueueListener{conns: make(chan net.Conn, 2), done: make(chan struct{})}
	handlerDone := make(chan struct{})
	go func() {
		svr.HandleListener(ln, false)
		close(handlerDone)
	}()

	silentServerSide, silentClient := net.Pipe()
	defer silentClient.Close()
	ln.conns <- silentServerSide

	probeServerSide, probeClient := net.Pipe()
	defer probeClient.Close()
	ln.conns <- probeServerSide
	// A plain (non-TLS) first byte is rejected at once because TLS is forced.
	go func() { _, _ = probeClient.Write([]byte{0x00}) }()

	_ = probeClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = probeClient.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "second connection was not handled while the first one was silent")

	close(ln.done)
	<-handlerDone
}

func TestHandleListenerRejectsBadTLSBeforeMux(t *testing.T) {
	for _, tc := range []struct {
		name    string
		head    byte
		invalid bool
		mux     bool
	}{
		{"invalid custom", 0x17, true, true},
		{"invalid standard", 0x16, true, true},
		{"stalled custom", 0x17, false, true},
		{"stalled standard", 0x16, false, true},
		{"stalled without mux", 0x16, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svr := &Service{cfg: &v1.ServerConfig{}, tlsConfig: &tls.Config{}}
				svr.cfg.Transport.TCPMux = &tc.mux
				// Leave the keepalive interval at zero. yamux would reject it and
				// close the pipe as soon as the first byte arrived if called early.
				ln := startPreLoginTestListener(t, svr)
				server, peer := net.Pipe()
				defer peer.Close()
				ln.conns <- server
				start := time.Now()
				time.Sleep(time.Second)
				_, err := peer.Write([]byte{tc.head})
				require.NoError(t, err)
				want := connReadTimeout
				if tc.invalid {
					synctest.Wait()
					_, err = peer.Write([]byte("bogus"))
					require.NoError(t, err)
					want = time.Second
				}
				_, err = peer.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, want, time.Since(start))
			})
		})
	}
}

func TestHandleListenerConcurrentLoginStreams(t *testing.T) {
	svr := newPreLoginTestService(t)
	session := openPreLoginTestSession(t, startPreLoginTestListener(t, svr))
	openStream := func() net.Conn {
		stream, err := session.Open()
		require.NoError(t, err)
		require.NoError(t, stream.SetDeadline(time.Now().Add(5*time.Second)))
		t.Cleanup(func() { _ = stream.Close() })
		return stream
	}

	control := openStream()
	writePreLoginTestLogin(t, control, "control")
	resp := readPreLoginTestLoginResp(t, control)
	require.Empty(t, resp.Error)
	ctl, ok := svr.ctlManager.GetByID(resp.RunID)
	require.True(t, ok)

	// RegisterControl appends each run ID before checking authentication.
	// Rejected logins must leave the control stream's prefixes untouched.
	streams := []net.Conn{openStream(), openStream()}
	writes := make(chan error, len(streams))
	for i, id := range []string{"first", "second"} {
		go func() { writes <- msg.WriteMsg(streams[i], &msg.Login{RunID: id}) }()
	}
	for _, stream := range streams {
		require.NoError(t, waitForResult(t, writes, "login write"))
		require.NotEmpty(t, readPreLoginTestLoginResp(t, stream).Error)
	}
	prefixes := ctl.xl.Spawn().ResetPrefixes()
	require.Len(t, prefixes, 1)
	require.Equal(t, resp.RunID, prefixes[0].Value)
}

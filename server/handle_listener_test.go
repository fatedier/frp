package server

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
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

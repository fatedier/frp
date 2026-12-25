package request

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRequestTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newRequest func(string) *Request
	}{
		{"HTTP", func(addr string) *Request { return New().HTTP().Addr(addr) }},
		{"TCP", func(addr string) *Request { return New().TCP().Addr(addr) }},
		{"CONNECT", func(addr string) *Request { return New().TCP().Port(80).Proxy("http://" + addr) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := listenWithoutReply(t)
			_, err := tc.newRequest(addr).Timeout(100 * time.Millisecond).Do()
			var netErr net.Error
			require.ErrorAs(t, err, &netErr)
			require.True(t, netErr.Timeout(), "expected timeout, got %v", err)
		})
	}
}

func listenWithoutReply(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()

		// Wait for the client to close, with a fallback if its timeout regresses.
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = io.Copy(io.Discard, conn)
		done <- err
	}()
	t.Cleanup(func() {
		ln.Close()
		require.NoError(t, <-done)
	})
	return ln.Addr().String()
}

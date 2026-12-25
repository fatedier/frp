package framework

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type stubClient struct {
	output string
	done   chan struct{}
}

func (c stubClient) Done() <-chan struct{} { return c.done }

func (c stubClient) WaitForOutput(pattern string, count int, _ time.Duration) error {
	if strings.Count(c.output, pattern) < count {
		return errors.New("missing output")
	}
	return nil
}

func TestWaitForClientReady(t *testing.T) {
	const proxy = `
		[[proxies]]
		name = "tcp"
		type = "tcp"
	`
	const visitors = `
		[[visitors]]
		name = "a"
		type = "stcp"
		[[visitors]]
		name = "b"
		type = "stcp"
	`
	path := filepath.Join(t.TempDir(), "client")
	require.NoError(t, os.WriteFile(path, []byte(proxy+visitors), 0o600))
	client := stubClient{done: make(chan struct{})}
	ready := func(opts ...RunProcessesOption) bool {
		return waitForClientReady(path, client, 0, newRunProcessesOptions(opts...), time.Second)
	}

	client.output = "[tcp] start proxy success\n"
	require.True(t, ready(WithReadyProxies(0, "tcp")))
	require.False(t, ready(WithReadyProxies(0, "tcp", "udp")))
	client.output += "[a] start visitor success\n"
	require.False(t, ready())
	client.output += "[b] start visitor success\n"
	require.True(t, ready())
	client.output = "[a] start visitor success\n[b] start visitor success\n"
	require.False(t, ready(), "the configured proxy has not started")

	require.NoError(t, os.WriteFile(path, []byte(visitors), 0o600))
	require.True(t, ready())
	client.output = "start visitor success\n"
	require.False(t, ready())
	client.output += "start visitor success\n"
	require.True(t, ready())
	client.output = "[a] start visitor success\nstart visitor success\n"
	require.True(t, ready())

	require.NoError(t, os.WriteFile(path, []byte("serverPort = 7000"), 0o600))
	require.False(t, ready())
	client.output = "login to server success"
	require.True(t, ready())
	exitOpts := newRunProcessesOptions(WithExpectClientExit(0))
	require.False(t, waitForClientReady(path, client, 0, exitOpts, 0))
	close(client.done)
	client.output = ""
	require.True(t, ready(WithExpectClientExit(0)))
}

func TestRunProcessesOptions(t *testing.T) {
	opts := newRunProcessesOptions(WithReadyProxies(0, "tcp", "udp"), WithExpectClientExit(1))
	require.Equal(t, []string{"tcp", "udp"}, opts.readyProxies[0])
	require.Empty(t, opts.readyProxies[1])
	require.False(t, opts.expectExit[0])
	require.True(t, opts.expectExit[1])
}

func TestTCPReadyAddr(t *testing.T) {
	require.Equal(t, "127.0.0.1:80", tcpReadyAddr("", 80))
	require.Equal(t, "127.0.0.1:80", tcpReadyAddr("0.0.0.0", 80))
	require.Equal(t, "[::1]:80", tcpReadyAddr("::", 80))
	require.Equal(t, "[2001:db8::1]:80", tcpReadyAddr("2001:db8::1", 80))
	require.Equal(t, "localhost:80", tcpReadyAddr("localhost", 80))
}

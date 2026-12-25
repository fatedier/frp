package framework

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/pkg/port"
)

func TestStartFrpsAndFrpcAndWait(t *testing.T) {
	echo, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("echo executable unavailable")
	}
	oldGomega, oldServer, oldClient := gomega.Default, TestContext.FRPServerPath, TestContext.FRPClientPath
	gomega.Default = gomega.NewWithT(t)
	TestContext.FRPServerPath, TestContext.FRPClientPath = echo, echo
	t.Cleanup(func() {
		gomega.Default, TestContext.FRPServerPath, TestContext.FRPClientPath = oldGomega, oldServer, oldClient
	})

	// Stand in for the control listener and use echo for the process output.
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer ln.Close()
	f := &Framework{}
	server := f.StartFrpsAndWait(ln.Addr().(*net.TCPAddr).Port, "-c", "server")
	defer server.Stop()
	require.Same(t, server, f.serverProcesses[0])
	require.NoError(t, ln.SetDeadline(time.Now().Add(time.Second)))
	conn, err := ln.Accept()
	require.NoError(t, err)
	conn.Close()

	client := f.StartFrpcAndWait("udp", "[udp] start proxy success")
	require.Same(t, client, f.clientProcesses[0])
	client = f.StartFrpcAndWait("tcp_test", "[test.tcp_test] start proxy success")
	require.Same(t, client, f.clientProcesses[1])
	err = gomega.InterceptGomegaFailure(func() {
		f.StartFrpcAndWait("tcp_test", "[other_tcp_test] start proxy success")
	})
	require.ErrorContains(t, err, "[tcp_test] start proxy success")
}

func TestRunClients(t *testing.T) {
	// Echo the config path and exit without requiring frpc or a running server.
	echo, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("echo executable unavailable")
	}
	oldGomega, oldPath := gomega.Default, TestContext.FRPClientPath
	gomega.Default = gomega.NewWithT(t)
	t.Cleanup(func() {
		gomega.Default, TestContext.FRPClientPath = oldGomega, oldPath
	})

	allocator := port.NewAllocator(10000, 11000, 1, 0)
	f := &Framework{
		TempDirectory: t.TempDir(),
		portAllocator: allocator,
		mockServers:   NewMockServers(allocator),
		usedPorts:     make(map[string]int),
	}
	t.Cleanup(f.mockServers.Close)

	first := f.RunClientsWithBinaries(echo, []string{consts.DefaultClientConfig}, WithExpectClientExit(0))
	serverPort := f.PortByName(consts.PortServerName)
	require.Positive(t, serverPort)
	TestContext.FRPClientPath = echo
	second := f.RunClients([]string{consts.DefaultClientConfig + `
		[[proxies]]
		name = "tcp"
		type = "tcp"
		remotePort = {{ .Port_TCP }}
	`}, WithExpectClientExit(0))

	require.Empty(t, f.serverProcesses)
	require.Len(t, first, 1)
	require.Len(t, second, 1)
	require.Len(t, f.clientProcesses, 2)
	require.Same(t, first[0], f.clientProcesses[0])
	require.Same(t, second[0], f.clientProcesses[1])
	require.Equal(t, serverPort, f.PortByName(consts.PortServerName))
	require.Positive(t, f.PortByName("Port_TCP"))
	require.Len(t, f.clientConfPaths, 2)
	for i, path := range f.clientConfPaths {
		require.Equal(t, "frp-e2e-client-"+strconv.Itoa(i+1), filepath.Base(path))
		require.Contains(t, f.clientProcesses[i].StdOutput(), path)
	}
	content, err := os.ReadFile(f.clientConfPaths[1])
	require.NoError(t, err)
	require.Contains(t, string(content), "serverPort = "+strconv.Itoa(serverPort))
	require.Contains(t, string(content), "remotePort = "+strconv.Itoa(f.PortByName("Port_TCP")))
}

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

func (c stubClient) WaitForOutputMatch(_ string, _ time.Duration, matches func(string) bool) error {
	if !matches(c.output) {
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

	client.output = "[othertcp] start proxy success\n[info] test.tcp] start proxy success\n"
	require.False(t, ready(WithReadyProxies(0, "tcp")))
	client.output = "[testXtcp] start proxy success\n"
	require.False(t, ready(WithReadyProxies(0, "test.tcp")))
	client.output = "[test.tcp] start proxy success\n"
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

	for _, config := range []string{
		"transport.protocol = \"wss\"\n" + proxy + "\n[[proxies]]\nname = \"udp\"\ntype = \"udp\"\n",
		"[common]\nprotocol = wss\n[tcp]\ntype = tcp\n[udp]\ntype = udp\n",
	} {
		require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
		client.output = "[tcp] start proxy success\n"
		require.False(t, ready())
		client.output += "[udp] start proxy success\n"
		require.True(t, ready())
	}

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

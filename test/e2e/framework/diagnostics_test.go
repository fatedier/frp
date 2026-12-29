package framework

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/mock/server"
	"github.com/fatedier/frp/test/e2e/pkg/port"
	"github.com/fatedier/frp/test/e2e/pkg/process"
)

func diagnosticFramework(t *testing.T) (*Framework, *bytes.Buffer) {
	t.Helper()
	gomega.RegisterTestingT(t)
	saved := TestContext
	t.Cleanup(func() { TestContext = saved })
	TestContext = TestContextType{}

	out := new(bytes.Buffer)
	f := &Framework{
		usedPorts:     make(map[string]int),
		portAllocator: port.NewAllocator(10000, 30000, 1, 0),
		specFailed:    func() bool { return true },
		diagWriter:    out,
	}
	t.Cleanup(f.AfterEach)
	f.BeforeEach()
	return f, out
}

func diagnosticTool(t *testing.T, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX utilities")
	}
	path, err := exec.LookPath(name)
	require.NoError(t, err)
	return path
}

func TestDiagnosticLaunchCorrelation(t *testing.T) {
	f, out := diagnosticFramework(t)
	current := diagnosticTool(t, "true")
	baseline := diagnosticTool(t, "false")
	TestContext.FRPServerPath, TestContext.FRPClientPath = current, current

	// Provide the listener used by the framework's server readiness check.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	serverPort := listener.Addr().(*net.TCPAddr).Port
	f.usedPorts[consts.PortServerName] = serverPort

	args := []string{"--plain"}
	cliServer, _, err := f.StartFrps(args...)
	require.NoError(t, err)
	args[0] = "changed"
	cliClient, _, err := f.StartFrpc()
	require.NoError(t, err)

	firstServer, first := f.RunProcesses(consts.DefaultServerConfig, []string{"first"}, WithExpectClientExit(0))
	secondServer, second := f.RunProcessesWithBinaries(baseline, current, consts.DefaultServerConfig,
		[]string{"second", "third"}, WithExpectClientExit(0), WithExpectClientExit(1))
	more := f.RunClients([]string{"fourth"}, WithExpectClientExit(0))
	last := f.RunClientsWithBinaries(baseline, []string{"fifth"}, WithExpectClientExit(0))

	require.Len(t, f.serverConfPaths, 2)
	require.Len(t, f.clientConfPaths, 5)
	require.Equal(t, []string{"--plain"}, f.processDiagnostics[0].args)
	rendered := strings.ReplaceAll(consts.DefaultServerConfig, "{{ ."+consts.PortServerName+" }}", fmt.Sprint(serverPort))
	want := []struct {
		role   string
		index  int
		binary string
		proc   *process.Process
		path   string
		config string
	}{
		{"frps", 0, current, cliServer, "", ""},
		{"frpc", 0, current, cliClient, "", ""},
		{"frps", 1, current, firstServer, f.serverConfPaths[0], rendered},
		{"frpc", 1, current, first[0], f.clientConfPaths[0], "first"},
		{"frps", 2, baseline, secondServer, f.serverConfPaths[1], rendered},
		{"frpc", 2, current, second[0], f.clientConfPaths[1], "second"},
		{"frpc", 3, current, second[1], f.clientConfPaths[2], "third"},
		{"frpc", 4, current, more[0], f.clientConfPaths[3], "fourth"},
		{"frpc", 5, baseline, last[0], f.clientConfPaths[4], "fifth"},
	}
	require.Len(t, f.processDiagnostics, len(want))
	for i, w := range want {
		d := f.processDiagnostics[i]
		require.Same(t, w.proc, d.proc)
		require.Equal(t, w.config, d.renderedConfig)
		require.Equal(t, w.path, d.configPath)
		require.NoError(t, d.startErr)
		if w.path != "" {
			require.Equal(t, []string{"-c", w.path}, d.args)
		}
	}
	f.AfterEach()
	sections := strings.Split(out.String(), "\n--- ")
	require.Len(t, sections, len(want)+1)
	for i, w := range want {
		heading := fmt.Sprintf("%s #%d ---\nbinary: %s\n", w.role, w.index, w.binary)
		require.True(t, strings.HasPrefix(sections[i+1], heading), "%s", sections[i+1])
		if w.path == "" {
			require.NotContains(t, sections[i+1], "config:")
			require.NotContains(t, sections[i+1], "[config]")
		} else {
			require.Contains(t, sections[i+1], "config: "+w.path)
			require.Contains(t, sections[i+1], "[config]\n"+w.config+"\n")
		}
	}

	f.BeforeEach()
	_, _, err = f.StartFrpc()
	require.NoError(t, err)
	require.Zero(t, f.processDiagnostics[0].index)
}

func TestDiagnosticConfigSnapshots(t *testing.T) {
	f, out := diagnosticFramework(t)
	TestContext.FRPServerPath = diagnosticTool(t, "true")
	TestContext.FRPClientPath = TestContext.FRPServerPath
	path := f.WriteTempFile("config with spaces", "original contents")
	link := filepath.Join(f.TempDirectory, "link")
	require.NoError(t, os.Symlink(path, link))
	launches := [][]string{
		{"-c", path},
		{"--config", path},
		{"-c=" + path},
		{"--config=" + path},
		{"-c" + path},
		{"verify", "-c", path},
		{"-c", link},
		{"-c", "first", "--config", path, "--", "-c", "ignored"},
	}
	for i, args := range launches {
		start := f.StartFrps
		if i%2 == 1 {
			start = f.StartFrpc
		}
		_, _, err := start(args...)
		require.NoError(t, err)
		d := f.processDiagnostics[i]
		require.Equal(t, "original contents", d.renderedConfig)
		require.Equal(t, args, d.args)
		require.Contains(t, []string{path, link}, d.configPath)
	}
	require.NoError(t, os.WriteFile(path, []byte("later contents"), 0o600))

	outside := filepath.Join(t.TempDir(), "external")
	require.NoError(t, os.WriteFile(outside, []byte("outside contents"), 0o600))
	escape := filepath.Join(f.TempDirectory, "escape")
	require.NoError(t, os.Symlink(outside, escape))
	relative, err := filepath.Rel(f.TempDirectory, outside)
	require.NoError(t, err)
	traversal := f.TempDirectory + string(os.PathSeparator) + relative
	dir := filepath.Join(f.TempDirectory, "subdir")
	require.NoError(t, os.Mkdir(dir, 0o700))
	for _, name := range []string{outside, traversal, escape, f.TempDirectory, dir, filepath.Join(f.TempDirectory, "missing")} {
		_, _, err := f.StartFrpc("--config", name)
		require.NoError(t, err)
		d := f.processDiagnostics[len(f.processDiagnostics)-1]
		require.Equal(t, name, d.configPath)
		require.Empty(t, d.renderedConfig)
	}
	require.Empty(t, (&Framework{}).configSnapshot(path))
	f.AfterEach()
	require.Equal(t, len(launches), strings.Count(out.String(), "original contents"))
	require.NotContains(t, out.String(), "later contents")
	require.NotContains(t, out.String(), "outside contents")
}

func TestDiagnosticConfigFlagSelection(t *testing.T) {
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"verify", "-c", "a"}, "a"},
		{[]string{"-c", "a", "--config", "b"}, "b"},
		{[]string{"-c=a", "-cb"}, "b"},
		{[]string{"-crelative=a"}, "relative=a"},
		{[]string{"--config=b", "--", "-c", "a"}, "b"},
		{[]string{"--", "-c", "a"}, ""},
		{[]string{"-c"}, ""},
		{[]string{"--config", "--", "-c", "a"}, ""},
	} {
		require.Equal(t, tc.path, configPathFromArgs(tc.args))
	}
}

func TestDiagnosticStartFailure(t *testing.T) {
	f, out := diagnosticFramework(t)
	TestContext.FRPServerPath = filepath.Join(f.TempDirectory, "missing")
	p, _, err := f.StartFrps("--plain")
	require.Error(t, err)
	require.Len(t, f.processDiagnostics, 1)
	require.Same(t, p, f.processDiagnostics[0].proc)
	require.ErrorIs(t, f.processDiagnostics[0].startErr, err)
	f.AfterEach()
	require.Contains(t, out.String(), "--- frps #0 ---")
	require.Contains(t, out.String(), "startErr="+err.Error())
	require.Contains(t, out.String(), "[stdout]\n\n[stderr]\n\n")
}

func TestDiagnosticManualStop(t *testing.T) {
	f, out := diagnosticFramework(t)
	TestContext.FRPClientPath = diagnosticTool(t, "sh")
	p, _, err := f.StartFrpc("-c", "echo final-out; echo final-err >&2; exit 7")
	require.NoError(t, err)
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client did not exit")
	}
	_ = p.Stop()
	f.AfterEach()
	require.Contains(t, out.String(), "exit: exited=true, exitErr=exit status 7")
	require.Contains(t, out.String(), "[stdout]\nfinal-out\n")
	require.Contains(t, out.String(), "[stderr]\nfinal-err\n")
}

func TestDiagnosticReasons(t *testing.T) {
	require.False(t, (&Framework{}).isSpecFailed())
	for _, tc := range []struct {
		debug  bool
		failed bool
		reason string
	}{
		{false, false, ""},
		{false, true, "spec failed"},
		{true, false, "debug"},
		{true, true, "debug, spec failed"},
	} {
		t.Run(fmt.Sprintf("debug=%t/failed=%t", tc.debug, tc.failed), func(t *testing.T) {
			f, out := diagnosticFramework(t)
			TestContext.Debug = tc.debug
			f.specFailed = func() bool { return tc.failed }
			TestContext.FRPServerPath = filepath.Join(f.TempDirectory, "missing")
			_, _, err := f.StartFrps("--log-level", "debug")
			require.Error(t, err)
			f.AfterEach()
			if tc.reason == "" {
				require.Empty(t, out.String())
				return
			}
			require.Contains(t, out.String(), "=== E2E Process Diagnostics ("+tc.reason+") ===")
			require.Contains(t, out.String(), "--- frps #0 ---")
			require.Contains(t, out.String(), `args: ["--log-level" "debug"]`)
		})
	}
}

func TestDiagnosticExcerpts(t *testing.T) {
	for _, limits := range []struct{ head, tail int }{{12 << 10, 4 << 10}, {8 << 10, 24 << 10}} {
		head, tail := limits.head, limits.tail
		exact := strings.Repeat("a", head+tail)
		require.Equal(t, exact, diagnosticExcerpt(exact, head, tail))
		prefix := strings.Repeat("a", head-1)
		suffix := strings.Repeat("b", tail-2)
		middle := "\u20acdiscarded\u20ac"
		got := diagnosticExcerpt(prefix+middle+suffix, head, tail)
		require.True(t, utf8.ValidString(got))
		require.Equal(t, fmt.Sprintf("%s\n... [truncated %d bytes] ...\n%s", prefix, len(middle), suffix), got)
	}
	require.Empty(t, diagnosticExcerpt("", 8, 4))
	require.Equal(t, "bad\ufffdbytes", diagnosticExcerpt("bad\xffbytes", 8, 4))
	require.Equal(t, "head\n... [truncated 3 bytes] ...\ntail", diagnosticExcerpt("head\xfftail", 4, 4))
}

func TestDiagnosticOutputLimits(t *testing.T) {
	f, out := diagnosticFramework(t)
	TestContext.FRPClientPath = diagnosticTool(t, "sh")
	TestContext.FRPServerPath = diagnosticTool(t, "true")
	content := strings.Repeat("h", 16<<10) + strings.Repeat("t", 24<<10)
	path := f.GenerateConfigFile(content)
	_, _, err := f.StartFrps("-c", path)
	require.NoError(t, err)
	_, _, err = f.RunFrpc("-c", `cat "$1"; cat "$1" >&2`, "sh", path)
	require.NoError(t, err)
	f.AfterEach()
	require.Contains(t, out.String(), "[config]\n"+diagnosticExcerpt(content, 12<<10, 4<<10))
	for _, name := range []string{"stdout", "stderr"} {
		require.Contains(t, out.String(), "["+name+"]\n"+diagnosticExcerpt(content, 8<<10, 24<<10))
	}
}

func TestSpecDiagnosticBudget(t *testing.T) {
	f, out := diagnosticFramework(t)
	config := strings.Repeat("\u20ac", (16<<10)/3)
	for i := range 20 {
		f.processDiagnostics = append(f.processDiagnostics, processDiagnostic{
			role: "frpc", index: i, configPath: "config", renderedConfig: config,
			proc: process.NewWithEnvs("frpc", nil, nil),
		})
	}
	f.AfterEach()
	require.LessOrEqual(t, out.Len(), 256<<10)
	require.GreaterOrEqual(t, out.Len(), (256<<10)-2)
	require.True(t, utf8.Valid(out.Bytes()))
	require.True(t, strings.HasSuffix(out.String(), "\n[spec diagnostic budget exceeded]\n"))
}

type diagnosticWriterFunc func([]byte) (int, error)

func (fn diagnosticWriterFunc) Write(p []byte) (int, error) { return fn(p) }

type diagnosticServer struct {
	server.Server
	closed bool
}

func (s *diagnosticServer) BindPort() int { return 0 }

func (s *diagnosticServer) Close() error {
	s.closed = true
	return nil
}

func TestDiagnosticWriteErrorCleanup(t *testing.T) {
	f, _ := diagnosticFramework(t)
	f.portAllocator = port.NewAllocator(20000, 20010, 1, 0)
	used := f.portAllocator.Get()
	require.Positive(t, used)
	f.usedPorts["used"] = used
	allocated := f.AllocPort()
	dir := f.TempDirectory
	mock, manual := &diagnosticServer{}, &diagnosticServer{}
	f.mockServers.servers = map[string]server.Server{"existing": mock}
	f.servers = append(f.servers, manual)
	f.SetEnvs([]string{"TEST_VALUE=value"})

	TestContext.FRPServerPath = diagnosticTool(t, "sh")
	TestContext.FRPClientPath = TestContext.FRPServerPath
	for _, start := range []func(...string) (*process.Process, string, error){f.StartFrps, f.StartFrpc} {
		p, _, err := start("-c", "echo ready; exec sleep 30")
		require.NoError(t, err)
		require.NoError(t, p.WaitForOutput("ready", 1, 5*time.Second))
	}
	f.serverConfPaths, f.clientConfPaths = []string{"server"}, []string{"client"}
	calls := 0
	f.diagWriter = diagnosticWriterFunc(func(p []byte) (int, error) {
		calls++
		require.Equal(t, 2, bytes.Count(p, []byte("exit: exited=true")))
		require.False(t, mock.closed || manual.closed)
		require.DirExists(t, dir)
		return 0, io.ErrClosedPipe
	})
	f.AfterEach()
	f.AfterEach()
	require.Equal(t, 1, calls)
	require.True(t, mock.closed && manual.closed)
	require.Nil(t, f.mockServers)
	require.Nil(t, f.servers)
	require.NoDirExists(t, dir)
	require.Empty(t, f.TempDirectory)
	require.Empty(t, f.osEnvs)
	require.Empty(t, f.usedPorts)
	require.Empty(t, f.allocatedPorts)
	require.Empty(t, f.serverConfPaths)
	require.Empty(t, f.clientConfPaths)
	require.Nil(t, f.serverProcesses)
	require.Nil(t, f.clientProcesses)
	require.Nil(t, f.processDiagnostics)
	available := make([]int, 0, 11)
	for range 11 {
		available = append(available, f.portAllocator.Get())
	}
	require.Contains(t, available, used)
	require.Contains(t, available, allocated)
}

func TestDiagnosticsLeaveMocksLazy(t *testing.T) {
	f, _ := diagnosticFramework(t)
	TestContext.FRPServerPath = filepath.Join(f.TempDirectory, "missing")
	config := "{{ .TCPEchoServerPort }} {{ .UDPEchoServerPort }} {{ .HTTPSimpleServerPort }}"
	path := f.GenerateConfigFile(config)
	_, _, err := f.StartFrps("-c", path)
	require.Error(t, err)
	require.NoError(t, os.Remove(path))
	wrote := false
	f.diagWriter = diagnosticWriterFunc(func(p []byte) (int, error) {
		wrote = true
		require.Contains(t, string(p), config)
		require.Empty(t, f.mockServers.servers)
		return len(p), nil
	})
	f.AfterEach()
	require.True(t, wrote)
}

package framework

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/test/e2e/pkg/port"
)

func TestFrameworkAllocatorScope(t *testing.T) {
	first, second := NewDefaultFramework(), NewDefaultFramework()
	require.Same(t, first.portAllocator, second.portAllocator)

	opt := Options{TotalParallelNode: 1, CurrentNodeIndex: 1, FromPortIndex: 10000, ToPortIndex: 30000}
	a, b := NewFramework(opt), NewFramework(opt)
	require.NotSame(t, a.portAllocator, b.portAllocator)
	require.NotSame(t, first.portAllocator, a.portAllocator)

	opt.TotalParallelNode = 2
	nodeOne := defaultPortAllocator(opt)
	opt.CurrentNodeIndex = 2
	require.NotSame(t, nodeOne, defaultPortAllocator(opt))
}

func TestFrameworkMockLifecycle(t *testing.T) {
	old := gomega.Default
	gomega.Default = gomega.NewWithT(t)
	t.Cleanup(func() { gomega.Default = old })

	f := &Framework{portAllocator: port.NewAllocator(30001, 30999, 1, 0), usedPorts: make(map[string]int)}
	t.Cleanup(f.AfterEach)
	f.BeforeEach()
	first := f.mockServers
	require.Empty(t, first.servers)
	require.Empty(t, f.usedPorts)
	require.Equal(t, f.TempDirectory, first.tempDir)
	require.Positive(t, f.PortByName(TCPEchoServerPort))
	require.Empty(t, f.usedPorts)
	f.AfterEach()
	require.Nil(t, f.mockServers)
	require.Zero(t, f.PortByName(TCPEchoServerPort))

	f.BeforeEach()
	require.NotSame(t, first, f.mockServers)
	require.Empty(t, f.mockServers.servers)
	require.Empty(t, f.usedPorts)
}

// Give each test a small, known pool so leaked and unexpected allocations are visible.
func mockFramework(t *testing.T, count int, tempDir string) (*Framework, []int) {
	t.Helper()
	ports := port.NewAllocator(30001, 30999, 1, 0).GetConsecutive(count)
	require.Len(t, ports, count)
	allocator := port.NewAllocator(ports[0], ports[count-1], 1, 0)
	f := &Framework{
		portAllocator: allocator,
		mockServers:   NewMockServers(allocator, tempDir),
		usedPorts:     make(map[string]int),
	}
	t.Cleanup(f.mockServers.Close)
	return f, ports
}

func TestPortByNameStartsOnlyRequestedMock(t *testing.T) {
	for _, name := range []string{TCPEchoServerPort, UDPEchoServerPort, HTTPSimpleServerPort} {
		t.Run(name, func(t *testing.T) {
			f, ports := mockFramework(t, 1, "")
			f.usedPorts["other"] = 42
			require.Equal(t, 42, f.PortByName("other"))
			require.Zero(t, f.PortByName(UDSEchoServerAddr))
			require.Empty(t, f.mockServers.servers)

			require.Equal(t, ports[0], f.PortByName(name))
			require.Equal(t, ports[0], f.PortByName(name))
			outs, allocated, err := f.RenderTemplates([]string{"{{ ." + name + " }}"})
			require.NoError(t, err)
			require.Equal(t, []string{strconv.Itoa(ports[0])}, outs)
			require.Empty(t, allocated)
			require.NotContains(t, f.usedPorts, name)
			require.Len(t, f.mockServers.servers, 1)
			require.Contains(t, f.mockServers.servers, name)
		})
	}
}

func TestRenderTemplatesStartsOnlyReferencedMocks(t *testing.T) {
	for _, tc := range []struct{ name, tmpl string }{
		{TCPEchoServerPort, "{{.TCPEchoServerPort}}"},
		{UDPEchoServerPort, "{{ .UDPEchoServerPort }}"},
		{HTTPSimpleServerPort, "{{- .HTTPSimpleServerPort -}}"},
		{TCPEchoServerPort, "{{\t\n.TCPEchoServerPort  \t}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ports := mockFramework(t, 1, "")
			_, _, err := f.RenderTemplates([]string{"TCPEchoServerPort {{ .UDPEchoServerPortExtra }}"})
			require.NoError(t, err)
			require.Empty(t, f.mockServers.servers)

			outs, allocated, err := f.RenderTemplates([]string{tc.tmpl, tc.tmpl})
			require.NoError(t, err)
			want := strconv.Itoa(ports[0])
			require.Equal(t, []string{want, want}, outs)
			require.Empty(t, allocated)
			require.Len(t, f.mockServers.servers, 1)
			require.Contains(t, f.mockServers.servers, tc.name)
			require.Equal(t, ports[0], f.PortByName(tc.name))
			require.Empty(t, f.usedPorts)
		})
	}
}

func TestMockUDSSocket(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run("fallback="+strconv.FormatBool(fallback), func(t *testing.T) {
			var dir string
			if !fallback {
				var err error
				dir, err = os.MkdirTemp("", "frp-e2e-*")
				require.NoError(t, err)
				t.Cleanup(func() { os.RemoveAll(dir) })
				require.NoError(t, os.WriteFile(filepath.Join(dir, "keep"), nil, 0o600))
			}
			f, ports := mockFramework(t, 1, dir)
			outs, _, err := f.RenderTemplates([]string{"{{- .UDSEchoServerAddr -}}"})
			require.NoError(t, err)
			addr := outs[0]
			require.Less(t, len(addr), 104)
			require.Equal(t, "uds.sock", filepath.Base(addr))
			require.FileExists(t, addr)
			require.Equal(t, ports[0], f.portAllocator.Get())

			f.mockServers.Close()
			require.NoFileExists(t, addr)
			if fallback {
				require.NoDirExists(t, filepath.Dir(addr))
			} else {
				require.Equal(t, filepath.Join(dir, "uds.sock"), addr)
				require.FileExists(t, filepath.Join(dir, "keep"))
			}
		})
	}
}

func TestMockServersCloseAfterPartialStartup(t *testing.T) {
	longDir := strings.Repeat("x", 104-len("/uds.sock"))
	f, ports := mockFramework(t, 2, longDir)
	mocks := f.mockServers
	require.Equal(t, ports[0], f.PortByName(TCPEchoServerPort))
	_, _, err := f.RenderTemplates([]string{"{{.UDPEchoServerPort}} {{.UDSEchoServerAddr}}"})
	require.ErrorContains(t, err, "socket path too long")
	_, _, err = f.RenderTemplates([]string{"{{.HTTPSimpleServerPort}}"})
	require.ErrorContains(t, err, "can't allocate port")
	require.Len(t, mocks.servers, 2)

	mocks.Close()
	require.Equal(t, ports, f.portAllocator.GetConsecutive(2))
	mocks.Close()
	require.Zero(t, f.portAllocator.Get())
	_, err = mocks.start(TCPEchoServerPort)
	require.ErrorContains(t, err, "closed")
}

func TestMockServersConcurrentStart(t *testing.T) {
	f, ports := mockFramework(t, 1, "")
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			outs, _, err := f.RenderTemplates([]string{"{{.TCPEchoServerPort}}"})
			if err != nil || len(outs) != 1 || outs[0] != strconv.Itoa(ports[0]) {
				t.Errorf("unexpected concurrent render: %v, %v", outs, err)
			}
		})
	}
	wg.Wait()
	require.Len(t, f.mockServers.servers, 1)
}

func TestRenderTemplatesRollsBackPorts(t *testing.T) {
	for _, tc := range []struct{ name, tmpl, message string }{
		{"allocation", "{{ .Port_Third }}", "can't allocate port"},
		{"mock startup", "{{.TCPEchoServerPort}}", "can't allocate port for TCPEchoServerPort"},
		{"parse", "{{", "unclosed action"},
		{"execute", `{{ index "x" 3 }}`, "error calling index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ports := mockFramework(t, 2, "")
			outs, allocated, err := f.RenderTemplates([]string{"{{ .Port_First }} {{ .Port_Second }}", tc.tmpl})
			require.ErrorContains(t, err, tc.message)
			require.Nil(t, outs)
			require.Nil(t, allocated)
			require.Equal(t, ports, f.portAllocator.GetConsecutive(2))
		})
	}
}

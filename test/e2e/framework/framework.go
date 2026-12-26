package framework

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"text/template"

	"github.com/onsi/ginkgo/v2"

	"github.com/fatedier/frp/test/e2e/mock/server"
	"github.com/fatedier/frp/test/e2e/pkg/port"
	"github.com/fatedier/frp/test/e2e/pkg/process"
)

type Options struct {
	TotalParallelNode int
	CurrentNodeIndex  int
	FromPortIndex     int
	ToPortIndex       int
}

func (opt Options) newPortAllocator() *port.Allocator {
	return port.NewAllocator(opt.FromPortIndex, opt.ToPortIndex, opt.TotalParallelNode, opt.CurrentNodeIndex-1)
}

var (
	defaultAllocatorsMu sync.Mutex
	defaultAllocators   = make(map[Options]*port.Allocator)
)

func defaultPortAllocator(opt Options) *port.Allocator {
	defaultAllocatorsMu.Lock()
	defer defaultAllocatorsMu.Unlock()
	if defaultAllocators[opt] == nil {
		defaultAllocators[opt] = opt.newPortAllocator()
	}
	return defaultAllocators[opt]
}

type Framework struct {
	TempDirectory string

	// ports used in this framework indexed by port name.
	usedPorts map[string]int

	// record ports allocated by this framework and release them after each test
	allocatedPorts []int

	// portAllocator to alloc port for this test case.
	portAllocator *port.Allocator

	// Multiple default mock servers used for e2e testing.
	mockServers *MockServers

	// beforeEachStarted indicates that BeforeEach has started
	beforeEachStarted bool

	serverConfPaths []string
	serverProcesses []*process.Process
	clientConfPaths []string
	clientProcesses []*process.Process

	processDiagnostics []processDiagnostic
	specFailed         func() bool
	diagWriter         io.Writer

	// Manual registered mock servers.
	servers []server.Server

	// used to generate unique config file name.
	configFileIndex int64

	// envs used to start processes, the form is `key=value`.
	osEnvs []string
}

func NewDefaultFramework() *Framework {
	suiteConfig, _ := ginkgo.GinkgoConfiguration()
	options := Options{
		TotalParallelNode: suiteConfig.ParallelTotal,
		CurrentNodeIndex:  suiteConfig.ParallelProcess,
		FromPortIndex:     10000,
		ToPortIndex:       30000,
	}
	return newFramework(defaultPortAllocator(options))
}

func NewFramework(opt Options) *Framework {
	return newFramework(opt.newPortAllocator())
}

func newFramework(allocator *port.Allocator) *Framework {
	f := &Framework{
		portAllocator: allocator,
		usedPorts:     make(map[string]int),
	}

	ginkgo.BeforeEach(f.BeforeEach)
	ginkgo.AfterEach(f.AfterEach)
	return f
}

// BeforeEach prepares a fresh directory and lazy mock servers for the spec.
func (f *Framework) BeforeEach() {
	f.beforeEachStarted = true

	dir, err := os.MkdirTemp(os.TempDir(), "frp-e2e-test-*")
	ExpectNoError(err)
	f.TempDirectory = dir

	f.mockServers = NewMockServers(f.portAllocator, f.TempDirectory)
}

func (f *Framework) AfterEach() {
	if !f.beforeEachStarted {
		return
	}
	f.beforeEachStarted = false

	// Stop all processes before collecting exit status and final output.
	for _, p := range f.serverProcesses {
		_ = p.Stop()
	}
	for _, p := range f.clientProcesses {
		_ = p.Stop()
	}
	if failed := f.isSpecFailed(); TestContext.Debug || failed {
		f.writeProcessDiagnostics(failed)
	}
	f.serverProcesses = nil
	f.clientProcesses = nil
	f.processDiagnostics = nil

	// close default mock servers
	if f.mockServers != nil {
		f.mockServers.Close()
		f.mockServers = nil
	}

	// close manual registered mock servers
	for _, s := range f.servers {
		s.Close()
	}
	f.servers = nil

	// clean directory
	os.RemoveAll(f.TempDirectory)
	f.TempDirectory = ""
	f.serverConfPaths = []string{}
	f.clientConfPaths = []string{}

	// release used ports
	for _, port := range f.usedPorts {
		f.portAllocator.Release(port)
	}
	f.usedPorts = make(map[string]int)

	// release allocated ports
	for _, port := range f.allocatedPorts {
		f.portAllocator.Release(port)
	}
	f.allocatedPorts = make([]int, 0)

	// clear os envs
	f.osEnvs = make([]string, 0)
}

var portRegex = regexp.MustCompile(`{{ \.Port.*? }}`)

// Return partial allocations on error so RenderTemplates can release them.
func (f *Framework) genPortsFromTemplates(templates []string) (map[string]int, error) {
	ports := make(map[string]int)
	for _, t := range templates {
		arrs := portRegex.FindAllString(t, -1)
		for _, str := range arrs {
			str = strings.TrimPrefix(str, "{{ .")
			str = strings.TrimSuffix(str, " }}")
			str = strings.TrimSpace(str)
			ports[str] = 0
		}
	}
	for name := range ports {
		port := f.portAllocator.GetByName(name)
		if port <= 0 {
			return ports, fmt.Errorf("can't allocate port for %s", name)
		}
		ports[name] = port
	}
	return ports, nil
}

// RenderTemplates allocates named ports and starts only the referenced mocks.
func (f *Framework) RenderTemplates(templates []string) (outs []string, ports map[string]int, err error) {
	ports, err = f.genPortsFromTemplates(templates)
	defer func(allocated map[string]int) {
		if err != nil {
			for _, p := range allocated {
				f.portAllocator.Release(p)
			}
		}
	}(ports)
	if err != nil {
		return nil, nil, err
	}

	params := make(map[string]any)
	for name, port := range ports {
		params[name] = port
	}

	for name, port := range f.usedPorts {
		params[name] = port
	}

	for _, t := range templates {
		if f.mockServers != nil {
			if err := f.mockServers.addTemplateParams(t, params); err != nil {
				return nil, nil, err
			}
		}
		tmpl, err := template.New("frp-e2e").Parse(t)
		if err != nil {
			return nil, nil, err
		}
		buffer := bytes.NewBuffer(nil)
		if err = tmpl.Execute(buffer, params); err != nil {
			return nil, nil, err
		}
		outs = append(outs, buffer.String())
	}
	return
}

func (f *Framework) PortByName(name string) int {
	if f.mockServers != nil {
		switch name {
		case TCPEchoServerPort, UDPEchoServerPort, HTTPSimpleServerPort:
			s, err := f.mockServers.start(name)
			if err != nil {
				ExpectNoError(err)
				return 0
			}
			return s.BindPort()
		}
	}
	return f.usedPorts[name]
}

// AllocPort returns a free port for the current spec and releases it in AfterEach.
// Call it from a spec or setup node, not from a Ginkgo container body: ports
// allocated while the tree is built are released after the first spec, while
// configs that captured them keep using the old value.
func (f *Framework) AllocPort() int {
	port := f.portAllocator.Get()
	ExpectTrue(port > 0, "alloc port failed")
	f.allocatedPorts = append(f.allocatedPorts, port)
	return port
}

func (f *Framework) AllocConsecutivePorts(count int) []int {
	ports := f.portAllocator.GetConsecutive(count)
	ExpectTrue(len(ports) == count, "alloc consecutive ports failed")
	f.allocatedPorts = append(f.allocatedPorts, ports...)
	return ports
}

func (f *Framework) RunServer(portName string, s server.Server) {
	f.servers = append(f.servers, s)
	if s.BindPort() > 0 && portName != "" {
		f.usedPorts[portName] = s.BindPort()
	}
	err := s.Run()
	ExpectNoError(err, "RunServer: with PortName %s", portName)
}

func (f *Framework) SetEnvs(envs []string) {
	f.osEnvs = envs
}

func (f *Framework) WriteTempFile(name string, content string) string {
	filePath := filepath.Join(f.TempDirectory, name)
	err := os.WriteFile(filePath, []byte(content), 0o600)
	ExpectNoError(err)
	return filePath
}

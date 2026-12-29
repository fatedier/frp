package framework

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/mock/server"
	"github.com/fatedier/frp/test/e2e/mock/server/httpserver"
	"github.com/fatedier/frp/test/e2e/mock/server/streamserver"
	"github.com/fatedier/frp/test/e2e/pkg/port"
)

const (
	TCPEchoServerPort    = "TCPEchoServerPort"
	UDPEchoServerPort    = "UDPEchoServerPort"
	UDSEchoServerAddr    = "UDSEchoServerAddr"
	HTTPSimpleServerPort = "HTTPSimpleServerPort"
)

var mockServerRegex = regexp.MustCompile(`{{-?\s*\.(` +
	TCPEchoServerPort + "|" + UDPEchoServerPort + "|" + UDSEchoServerAddr + "|" + HTTPSimpleServerPort + `)\s*-?}}`)

type MockServers struct {
	portAllocator *port.Allocator
	tempDir       string
	ownsTempDir   bool

	mu        sync.Mutex
	closeOnce sync.Once
	servers   map[string]server.Server
}

func NewMockServers(portAllocator *port.Allocator, tempDir string) *MockServers {
	return &MockServers{
		portAllocator: portAllocator,
		tempDir:       tempDir,
		servers:       make(map[string]server.Server),
	}
}

func (m *MockServers) start(name string) (server.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.servers == nil {
		return nil, fmt.Errorf("mock servers are closed")
	}
	if s := m.servers[name]; s != nil {
		return s, nil
	}

	var s server.Server
	if name == UDSEchoServerAddr {
		addr, err := m.udsAddr()
		if err != nil {
			return nil, err
		}
		s = streamserver.New(streamserver.Unix, streamserver.WithBindAddr(addr))
	} else {
		p := m.portAllocator.Get()
		if p <= 0 {
			return nil, fmt.Errorf("can't allocate port for %s", name)
		}
		switch name {
		case TCPEchoServerPort:
			s = streamserver.New(streamserver.TCP, streamserver.WithBindPort(p))
		case UDPEchoServerPort:
			s = streamserver.New(streamserver.UDP, streamserver.WithBindPort(p))
		case HTTPSimpleServerPort:
			s = httpserver.New(httpserver.WithBindPort(p), httpserver.WithResponse([]byte(consts.TestString)))
		default:
			m.portAllocator.Release(p)
			return nil, fmt.Errorf("unknown mock server %q", name)
		}
	}

	if err := s.Run(); err != nil {
		m.portAllocator.Release(s.BindPort())
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	m.servers[name] = s
	return s, nil
}

func (m *MockServers) udsAddr() (string, error) {
	if m.tempDir == "" {
		dir, err := os.MkdirTemp("", "frp-e2e-*")
		if err != nil {
			return "", err
		}
		m.tempDir = dir
		m.ownsTempDir = true
	}

	addr := filepath.Join(m.tempDir, "uds.sock")
	// macOS sun_path must have room for a trailing NUL.
	if len(addr) >= 104 {
		return "", fmt.Errorf("unix socket path too long: %s", addr)
	}
	return addr, nil
}

func (m *MockServers) addTemplateParams(t string, params map[string]any) error {
	for _, match := range mockServerRegex.FindAllStringSubmatch(t, -1) {
		name := match[1]
		s, err := m.start(name)
		if err != nil {
			return err
		}
		if name == UDSEchoServerAddr {
			params[name] = s.BindAddr()
		} else {
			params[name] = s.BindPort()
		}
	}
	return nil
}

func (m *MockServers) Close() {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for name, s := range m.servers {
			_ = s.Close()
			if name == UDSEchoServerAddr {
				_ = os.Remove(s.BindAddr())
			} else {
				m.portAllocator.Release(s.BindPort())
			}
		}
		m.servers = nil
		if m.ownsTempDir {
			_ = os.RemoveAll(m.tempDir)
		}
	})
}

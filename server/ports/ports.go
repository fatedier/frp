package ports

import (
	"errors"
	"math/bits"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"time"

	"k8s.io/utils/clock"

	"github.com/fatedier/frp/pkg/config/types"
)

const (
	MinPort                    = 1
	MaxPort                    = 65535
	MaxPortReservedDuration    = time.Duration(24) * time.Hour
	CleanReservedPortsInterval = time.Hour

	maxTryTimes = 5
)

var (
	ErrPortAlreadyUsed = errors.New("port already used")
	ErrPortNotAllowed  = errors.New("port not allowed")
	ErrPortUnAvailable = errors.New("port unavailable")
	ErrNoAvailablePort = errors.New("no available port")
)

type PortCtx struct {
	ProxyName  string
	Port       int
	Closed     bool
	UpdateTime time.Time
}

type portSet [1024]uint64

func (s *portSet) set(port int) {
	s[port/64] |= 1 << (port % 64)
}

func (s *portSet) clear(port int) {
	s[port/64] &^= 1 << (port % 64)
}

func (s *portSet) has(port int) bool {
	return s[port/64]&(1<<(port%64)) != 0
}

type Manager struct {
	reservedPorts map[string]*PortCtx
	usedPorts     map[int]*PortCtx
	allowed       portSet
	free          portSet
	minRandomPort int
	maxRandomPort int

	bindAddr string
	netType  string
	probeFn  func(int) bool // Optional test hook set before the first Acquire.
	clock    clock.WithTicker
	mu       sync.Mutex

	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

func NewManager(netType string, bindAddr string, allowPorts []types.PortsRange) *Manager {
	return newManagerWithClock(netType, bindAddr, allowPorts, clock.RealClock{})
}

func newManagerWithClock(netType string, bindAddr string, allowPorts []types.PortsRange, clk clock.WithTicker) *Manager {
	if clk == nil {
		clk = clock.RealClock{}
	}
	pm := &Manager{
		reservedPorts: make(map[string]*PortCtx),
		usedPorts:     make(map[int]*PortCtx),
		bindAddr:      bindAddr,
		netType:       netType,
		clock:         clk,
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	if len(allowPorts) == 0 {
		for i := range pm.allowed {
			pm.allowed[i] = ^uint64(0)
		}
		pm.allowed.clear(0)
		// Privileged ports are still available for explicit requests.
		pm.minRandomPort, pm.maxRandomPort = 1024, MaxPort
	} else {
		pm.minRandomPort = MaxPort
		for _, pair := range allowPorts {
			start, end := pair.Start, pair.End
			if pair.Single != 0 {
				start, end = pair.Single, pair.Single
			}
			start, end = max(start, MinPort), min(end, MaxPort)
			if start > end {
				continue
			}
			pm.minRandomPort = min(pm.minRandomPort, start)
			pm.maxRandomPort = max(pm.maxRandomPort, end)
			for p := start; p <= end; p++ {
				pm.allowed.set(p)
			}
		}
	}
	pm.free = pm.allowed
	go pm.cleanReservedPortsWorker()
	return pm
}

func (pm *Manager) Acquire(name string, port int) (int, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if port != 0 {
		if port < MinPort || port > MaxPort || !pm.allowed.has(port) {
			return 0, ErrPortNotAllowed
		}
		if !pm.free.has(port) {
			return 0, ErrPortAlreadyUsed
		}
		if !pm.probeAndAcquireLocked(name, port) {
			return 0, ErrPortUnAvailable
		}
		return port, nil
	}

	// A reservation gets one attempt before the random probes.
	tried := make([]int, 0, maxTryTimes+1)
	if ctx := pm.reservedPorts[name]; ctx != nil && pm.free.has(ctx.Port) {
		if pm.probeAndAcquireLocked(name, ctx.Port) {
			return ctx.Port, nil
		}
		tried = append(tried, ctx.Port)
	}
	for range maxTryTimes {
		port = pm.randomPortLocked(tried)
		if port == 0 {
			break
		}
		if pm.probeAndAcquireLocked(name, port) {
			return port, nil
		}
		tried = append(tried, port)
	}
	return 0, ErrNoAvailablePort
}

func (pm *Manager) randomPortLocked(tried []int) int {
	if pm.minRandomPort > pm.maxRandomPort {
		return 0
	}
	start := pm.minRandomPort + rand.IntN(pm.maxRandomPort-pm.minRandomPort+1)
	last := pm.maxRandomPort / 64
	wordCount := last - pm.minRandomPort/64 + 1
	var port, total int
	for offset := range wordCount {
		i := start/64 + offset
		if i > last {
			i -= wordCount
		}
		word := pm.free[i]
		for _, p := range tried {
			if p/64 == i {
				word &^= 1 << (p % 64)
			}
		}
		if word == 0 {
			continue
		}
		if offset == 0 && word&(1<<(start%64)) != 0 {
			return start
		}

		// On a miss, use reservoir sampling weighted by the number of free
		// bits in each word. This avoids favoring ports after large gaps.
		n := bits.OnesCount64(word)
		total += n
		if k := rand.IntN(total); k < n {
			for range k {
				word &= word - 1
			}
			port = i*64 + bits.TrailingZeros64(word)
		}
	}
	return port
}

// The caller holds pm.mu and has selected a free port. Clearing free while
// keeping the port out of usedPorts prevents concurrent Acquire and Release
// from touching it while the socket probe runs unlocked.
func (pm *Manager) probeAndAcquireLocked(name string, port int) bool {
	pm.free.clear(port)
	pm.mu.Unlock()
	available := pm.isPortAvailable(port)
	pm.mu.Lock()
	if !available {
		pm.free.set(port)
		return false
	}

	ctx := &PortCtx{ProxyName: name, Port: port, UpdateTime: pm.clock.Now()}
	pm.usedPorts[port] = ctx
	pm.reservedPorts[name] = ctx
	return true
}

func (pm *Manager) isPortAvailable(port int) bool {
	if pm.probeFn != nil {
		return pm.probeFn(port)
	}
	if pm.netType == "udp" {
		addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(pm.bindAddr, strconv.Itoa(port)))
		if err != nil {
			return false
		}
		l, err := net.ListenUDP("udp", addr)
		if err != nil {
			return false
		}
		l.Close()
		return true
	}

	l, err := net.Listen(pm.netType, net.JoinHostPort(pm.bindAddr, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func (pm *Manager) Release(port int) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if ctx, ok := pm.usedPorts[port]; ok {
		pm.free.set(port)
		delete(pm.usedPorts, port)
		ctx.Closed = true
		ctx.UpdateTime = pm.clock.Now()
	}
}

// Close stops reservation cleanup. Acquiring and releasing ports remains safe.
func (pm *Manager) Close() {
	pm.closeOnce.Do(func() {
		if pm.stopCh != nil {
			close(pm.stopCh)
			<-pm.doneCh
		}
	})
}

func (pm *Manager) cleanReservedPortsWorker() {
	defer close(pm.doneCh)
	ticker := pm.clock.NewTicker(CleanReservedPortsInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C():
			pm.cleanReservedPortsOnce()
		case <-pm.stopCh:
			return
		}
	}
}

func (pm *Manager) cleanReservedPortsOnce() {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	for name, ctx := range pm.reservedPorts {
		if ctx.Closed && pm.clock.Since(ctx.UpdateTime) > MaxPortReservedDuration {
			delete(pm.reservedPorts, name)
		}
	}
}

package port

import (
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
)

const defaultBlockSize = 4

type Allocator struct {
	reserved  sets.Set[int]
	used      sets.Set[int]
	freeQueue []int
	freeHead  int
	mu        sync.Mutex
}

// NewAllocator assigns blocks of four ports in [from, to] to nodes in round-robin order.
// For example, with ports 10-25 and two nodes, node 0 owns 10-13 and 18-21,
// and node 1 owns 14-17 and 22-25.
func NewAllocator(from int, to int, mod int, index int) *Allocator {
	pa := &Allocator{
		reserved: sets.New[int](),
		used:     sets.New[int](),
	}
	if mod <= 0 || from > to || index < 0 || index >= mod {
		return pa
	}

	var blocks []int
	for i := from; i <= to; i += defaultBlockSize {
		if ((i-from)/defaultBlockSize)%mod == index {
			blocks = append(blocks, i)
		}
	}
	if len(blocks) == 0 {
		return pa
	}

	// Rotate once so nodes keep their block boundaries and releases stay FIFO.
	offset := rand.IntN(len(blocks))
	pa.freeQueue = make([]int, 0, len(blocks)*defaultBlockSize)
	for i := range blocks {
		start := blocks[(i+offset)%len(blocks)]
		for p := start; p <= min(start+defaultBlockSize-1, to); p++ {
			pa.freeQueue = append(pa.freeQueue, p)
			pa.reserved.Insert(p)
		}
	}
	return pa
}

func (pa *Allocator) Get() int {
	return pa.GetByName("")
}

func (pa *Allocator) GetByName(portName string) int {
	var from, to int
	if portName != "" {
		builder, err := unmarshalFromName(portName)
		if err != nil {
			fmt.Println(err, portName)
			return 0
		}
		from, to = builder.rangePortFrom, builder.rangePortTo
	}

	pa.mu.Lock()
	defer pa.mu.Unlock()
	defer pa.compactQueue()

	for i := pa.freeHead; i < len(pa.freeQueue); i++ {
		p := pa.freeQueue[i]
		if !pa.reserved.Has(p) || (from > 0 && (p < from || p > to)) {
			continue
		}
		pa.takeAt(i)
		if isPortAvailable(p) {
			return p
		}
	}
	return 0
}

func isPortAvailable(port int) bool {
	// On macOS a wildcard bind can succeed while the loopback address is in use.
	// frpc and the test clients connect to 127.0.0.1, so a process holding the
	// port on the IPv4 wildcard address would receive their connections. Probe
	// that address and 127.0.0.1 with tcp4/udp4. frps binds 0.0.0.0 with "tcp",
	// which uses the dual-stack [::] wildcard on macOS, so also probe the
	// wildcard address with "tcp"/"udp" to catch IPv6-only listeners.
	for _, probe := range []struct {
		host       string
		tcpNetwork string
		udpNetwork string
	}{
		{"0.0.0.0", "tcp4", "udp4"},
		{"127.0.0.1", "tcp4", "udp4"},
		{"0.0.0.0", "tcp", "udp"},
	} {
		addr := net.JoinHostPort(probe.host, strconv.Itoa(port))
		l, err := net.Listen(probe.tcpNetwork, addr)
		if err != nil {
			return false
		}
		l.Close()

		udpAddr, err := net.ResolveUDPAddr(probe.udpNetwork, addr)
		if err != nil {
			return false
		}
		udpConn, err := net.ListenUDP(probe.udpNetwork, udpAddr)
		if err != nil {
			return false
		}
		udpConn.Close()
	}
	return true
}

func (pa *Allocator) takeAt(i int) {
	p := pa.freeQueue[i]
	pa.reserved.Delete(p)
	pa.used.Insert(p)

	if i == pa.freeHead {
		pa.freeHead++
	} else {
		// A later Release must not reactivate this out-of-order slot.
		pa.freeQueue[i] = 0
	}
}

// Numerically consecutive ports can occupy different queue positions after releases.
func (pa *Allocator) takePort(p int) {
	pa.takeAt(pa.freeHead + slices.Index(pa.freeQueue[pa.freeHead:], p))
}

func (pa *Allocator) compactQueue() {
	for pa.freeHead < len(pa.freeQueue) && !pa.reserved.Has(pa.freeQueue[pa.freeHead]) {
		pa.freeHead++
	}
	dead := len(pa.freeQueue) - pa.reserved.Len()
	if dead > 0 && (pa.reserved.Len() == 0 || (dead >= 64 && dead >= pa.reserved.Len())) {
		live := pa.freeQueue[:0]
		for _, p := range pa.freeQueue[pa.freeHead:] {
			if pa.reserved.Has(p) {
				live = append(live, p)
			}
		}
		pa.freeQueue = live
		pa.freeHead = 0
	}
}

// GetConsecutive allocates an available run of count ports in ascending order.
func (pa *Allocator) GetConsecutive(count int) []int {
	if count <= 0 {
		return nil
	}
	if count == 1 {
		p := pa.Get()
		if p <= 0 {
			return nil
		}
		return []int{p}
	}

	pa.mu.Lock()
	defer pa.mu.Unlock()
	defer pa.compactQueue()

	if pa.reserved.Len() < count {
		return nil
	}

nextStart:
	for _, start := range pa.freeQueue[pa.freeHead:] {
		for offset := range count {
			if !pa.reserved.Has(start + offset) {
				continue nextStart
			}
		}
		for offset := range count {
			p := start + offset
			if !isPortAvailable(p) {
				pa.takePort(p)
				continue nextStart
			}
		}

		ports := make([]int, count)
		for offset := range ports {
			ports[offset] = start + offset
			pa.takePort(ports[offset])
		}
		return ports
	}
	return nil
}

func (pa *Allocator) Release(port int) {
	if port <= 0 {
		return
	}

	pa.mu.Lock()
	defer pa.mu.Unlock()

	if pa.used.Has(port) {
		pa.used.Delete(port)
		pa.reserved.Insert(port)
		pa.freeQueue = append(pa.freeQueue, port)
	}
}

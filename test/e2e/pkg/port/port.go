package port

import (
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
)

const defaultBlockSize = 4

type Allocator struct {
	reserved sets.Set[int]
	used     sets.Set[int]
	mu       sync.Mutex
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

	for i := from; i <= to; i++ {
		if ((i-from)/defaultBlockSize)%mod == index {
			pa.reserved.Insert(i)
		}
	}
	return pa
}

func (pa *Allocator) Get() int {
	return pa.GetByName("")
}

func (pa *Allocator) GetByName(portName string) int {
	var builder *nameBuilder
	if portName == "" {
		builder = &nameBuilder{}
	} else {
		var err error
		builder, err = unmarshalFromName(portName)
		if err != nil {
			fmt.Println(err, portName)
			return 0
		}
	}

	pa.mu.Lock()
	defer pa.mu.Unlock()

	for {
		port := pa.getByRange(builder.rangePortFrom, builder.rangePortTo)
		if port == 0 {
			return 0
		}

		pa.used.Insert(port)
		if isPortAvailable(port) {
			return port
		}
	}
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

func (pa *Allocator) getByRange(from, to int) int {
	for port := range pa.reserved {
		if from <= 0 || (port >= from && port <= to) {
			pa.reserved.Delete(port)
			return port
		}
	}
	return 0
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

	if pa.reserved.Len() < count {
		return nil
	}
	starts := pa.reserved.UnsortedList()
	rand.Shuffle(len(starts), func(i, j int) { starts[i], starts[j] = starts[j], starts[i] })

nextStart:
	for _, start := range starts {
		for offset := range count {
			if !pa.reserved.Has(start + offset) {
				continue nextStart
			}
		}
		for offset := range count {
			p := start + offset
			if !isPortAvailable(p) {
				pa.reserved.Delete(p)
				pa.used.Insert(p)
				continue nextStart
			}
		}

		ports := make([]int, count)
		for offset := range ports {
			ports[offset] = start + offset
		}
		pa.reserved.Delete(ports...)
		pa.used.Insert(ports...)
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
	}
}

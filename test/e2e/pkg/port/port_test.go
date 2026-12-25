package port

import (
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestNewAllocatorPartitions(t *testing.T) {
	const from, to = 10000, 30000
	for _, mod := range []int{1, 16, 32, 64, 256} {
		t.Run(strconv.Itoa(mod), func(t *testing.T) {
			seen := sets.New[int]()
			for index := range mod {
				pa := NewAllocator(from, to, mod, index)
				require.NotEmpty(t, pa.reserved, "node %d of %d has no ports", index, mod)
				for p := range pa.reserved {
					if p < from || p > to || ((p-from)/4)%mod != index || seen.Has(p) {
						t.Fatalf("unexpected port %d for node %d of %d", p, index, mod)
					}
					seen.Insert(p)
				}
			}
			require.Len(t, seen, to-from+1)
		})
	}
}

func TestNewAllocatorInvalidBounds(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		from, to, mod, index int
	}{
		{"zero nodes", 10000, 10020, 0, 0},
		{"negative nodes", 10000, 10020, -1, 0},
		{"reversed range", 10020, 10000, 1, 0},
		{"negative index", 10000, 10020, 2, -1},
		{"index past last node", 10000, 10020, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pa := NewAllocator(tc.from, tc.to, tc.mod, tc.index)
			require.NotNil(t, pa.reserved)
			require.NotNil(t, pa.used)
			require.Empty(t, pa.reserved)
			require.Empty(t, pa.used)
			require.Zero(t, pa.Get())
		})
	}
}

func TestAllocatorRotatesWholeBlocks(t *testing.T) {
	want := []int{
		10000, 10001, 10002, 10003,
		10008, 10009, 10010, 10011,
		10016, 10017, 10018, 10019,
		10024, 10025,
	}
	starts := sets.New[int]()
	for range 64 {
		pa := NewAllocator(10000, 10025, 2, 0)
		require.Len(t, pa.freeQueue, len(want))
		offset := slices.Index(want, pa.freeQueue[0])
		require.Zero(t, offset%defaultBlockSize)
		require.Equal(t, append(slices.Clone(want[offset:]), want[:offset]...), pa.freeQueue)
		starts.Insert(offset)
	}
	require.Greater(t, starts.Len(), 1)
	require.Empty(t, NewAllocator(10000, 10001, 2, 1).freeQueue)
}

func freeBlock(t *testing.T) []int {
	t.Helper()
	ports := NewAllocator(31000, 31999, 1, 0).GetConsecutive(defaultBlockSize)
	require.Len(t, ports, defaultBlockSize)
	return ports
}

func TestAllocatorReleaseToTail(t *testing.T) {
	ports := freeBlock(t)
	pa := NewAllocator(ports[0], ports[3], 1, 0)
	pa.Release(0)
	pa.Release(ports[0])
	pa.Release(ports[3] + 1)
	for range 20 {
		for _, p := range ports {
			require.Equal(t, p, pa.Get())
			pa.Release(p)
			pa.Release(p)
		}
	}
	require.Less(t, pa.freeHead, 64)
	require.Equal(t, ports, pa.freeQueue[pa.freeHead:])
}

func TestAllocatorCompactsTombstones(t *testing.T) {
	pa := NewAllocator(10000, 10129, 1, 0)
	order := slices.Clone(pa.freeQueue)
	pa.takeAt(90)
	for range 63 {
		pa.takeAt(pa.freeHead)
		pa.compactQueue()
	}
	require.Equal(t, 63, pa.freeHead)
	require.Len(t, pa.freeQueue, 130)
	pa.takeAt(pa.freeHead)
	pa.compactQueue()
	require.Zero(t, pa.freeHead)
	require.Len(t, pa.freeQueue, 65)
	require.Equal(t, slices.Delete(order, 90, 91)[64:], pa.freeQueue)
}

func TestAllocatorCompactsWithPinnedHead(t *testing.T) {
	ports := freeBlock(t)
	pa := NewAllocator(ports[0], ports[3], 1, 0)
	name := GenName("range", WithRangePorts(ports[1], ports[3]))
	for i := range 1024 {
		p := pa.GetByName(name)
		require.Equal(t, ports[1+i%3], p)
		pa.Release(p)
		require.LessOrEqual(t, len(pa.freeQueue), 64+len(ports))
		require.Zero(t, pa.freeHead)
	}

	// After 1024 releases the last three ports have rotated by one.
	require.Len(t, pa.freeQueue, len(ports))
	for _, p := range []int{ports[0], ports[2], ports[3], ports[1]} {
		require.Equal(t, p, pa.Get())
	}
}

func TestAllocatorRangeFIFO(t *testing.T) {
	ports := freeBlock(t)
	pa := NewAllocator(ports[0], ports[3], 1, 0)
	name := GenName("range", WithRangePorts(ports[1], ports[3]))
	require.Equal(t, ports[1], pa.GetByName(name))
	pa.Release(ports[1])
	require.Equal(t, ports[2], pa.GetByName(name))
	require.Equal(t, ports[0], pa.GetByName(""))
	require.Equal(t, ports[3], pa.Get())
	require.Equal(t, ports[1], pa.Get())
	require.Zero(t, pa.Get())
	require.Empty(t, pa.freeQueue)
	require.Zero(t, pa.freeHead)
}

func TestGetConsecutiveFIFO(t *testing.T) {
	ports := freeBlock(t)
	pa := NewAllocator(ports[0], ports[3], 1, 0)
	require.Equal(t, ports[:2], pa.GetConsecutive(2))
	pa.Release(ports[0])
	pa.Release(ports[1])
	require.Equal(t, ports[2:], pa.GetConsecutive(2))
	require.Equal(t, ports[:2], pa.GetConsecutive(2))

	// Leave the oldest port isolated and take a run from the middle.
	for _, i := range []int{0, 2, 3} {
		pa.Release(ports[i])
	}
	require.Equal(t, ports[2:], pa.GetConsecutive(2))
	for _, p := range ports[1:] {
		pa.Release(p)
	}
	for _, p := range ports {
		require.Equal(t, p, pa.Get())
	}
}

func TestGetConsecutiveEvictsOnlyBusyPort(t *testing.T) {
	ports := freeBlock(t)
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[1])))
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })

	pa := NewAllocator(ports[0], ports[3], 1, 0)
	require.Nil(t, pa.GetConsecutive(3))
	require.Equal(t, sets.New(ports[1]), pa.used)
	require.Equal(t, ports[0], pa.Get())
	require.Equal(t, ports[2:], pa.GetConsecutive(2))
}

func TestAllocatorConcurrent(t *testing.T) {
	ports := NewAllocator(31000, 31999, 1, 0).GetConsecutive(32)
	require.Len(t, ports, 32)
	pa := NewAllocator(ports[0], ports[31], 1, 0)
	name := GenName("range", WithRangePorts(ports[0], ports[31]))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 12 {
				var got []int
				switch i % 3 {
				case 0:
					got = []int{pa.Get()}
				case 1:
					got = []int{pa.GetByName(name)}
				case 2:
					got = pa.GetConsecutive(2)
				}
				if len(got) == 0 || got[0] <= 0 {
					t.Errorf("allocation failed: %v", got)
					return
				}
				for _, p := range got {
					pa.Release(p)
				}
			}
		})
	}
	wg.Wait()
	require.Empty(t, pa.used)
	require.ElementsMatch(t, ports, pa.reserved.UnsortedList())
}

func TestGetConsecutive(t *testing.T) {
	pa := NewAllocator(10000, 30000, 16, 0)
	require.Nil(t, pa.GetConsecutive(-1))
	require.Nil(t, pa.GetConsecutive(0))
	require.Nil(t, pa.GetConsecutive(defaultBlockSize+1))

	allocated := sets.New[int]()
	for range 2 {
		ports := pa.GetConsecutive(3)
		require.Len(t, ports, 3)
		require.Equal(t, []int{ports[0], ports[0] + 1, ports[0] + 2}, ports)
		require.False(t, allocated.HasAny(ports...))
		require.True(t, pa.used.HasAll(ports...))
		require.False(t, pa.reserved.HasAny(ports...))
		allocated.Insert(ports...)
	}
}

func TestGetConsecutiveRelease(t *testing.T) {
	ports := NewAllocator(10000, 30000, 1, 0).GetConsecutive(3)
	require.Len(t, ports, 3)
	pa := NewAllocator(ports[0], ports[2], 1, 0)
	require.Equal(t, ports, pa.GetConsecutive(3))
	require.Nil(t, pa.GetConsecutive(1))

	pa.Release(ports[1])
	require.Equal(t, []int{ports[1]}, pa.GetConsecutive(1))
	for _, p := range ports {
		pa.Release(p)
	}
	require.Equal(t, ports, pa.GetConsecutive(3))
}

func requireAllocatorSkipsPort(t *testing.T, busy int) {
	t.Helper()

	pa := NewAllocator(busy, busy, 1, 0)
	require.Zero(t, pa.Get())
	require.False(t, pa.reserved.Has(busy))
	require.True(t, pa.used.Has(busy))

	pa = NewAllocator(busy, busy, 1, 0)
	require.Zero(t, pa.GetByName(GenName("busy", WithRangePorts(busy-1, busy))))
	require.False(t, pa.reserved.Has(busy))
	require.True(t, pa.used.Has(busy))

	pa = NewAllocator(busy, busy+1, 1, 0)
	require.Nil(t, pa.GetConsecutive(2))
	require.False(t, pa.reserved.Has(busy))
	require.True(t, pa.used.Has(busy))
	require.True(t, pa.reserved.Has(busy+1))
}

func TestAllocatorSkipsLoopbackListeners(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			var busy int
			if network == "tcp" {
				l, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { l.Close() })
				busy = l.Addr().(*net.TCPAddr).Port
			} else {
				conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				require.NoError(t, err)
				t.Cleanup(func() { conn.Close() })
				busy = conn.LocalAddr().(*net.UDPAddr).Port
			}

			requireAllocatorSkipsPort(t, busy)
		})
	}
}

func TestAllocatorSkipsIPv4WildcardListeners(t *testing.T) {
	// Another process may hold the port on the IPv4 wildcard address, and
	// macOS would deliver connections to 127.0.0.1 to that process. Occupy the
	// port over IPv4 deliberately: "tcp" and "udp" listeners on 0.0.0.0 bind
	// the IPv6 wildcard address instead.
	for _, network := range []string{"tcp4", "udp4"} {
		t.Run(network, func(t *testing.T) {
			var busy int
			if network == "tcp4" {
				l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero})
				require.NoError(t, err)
				t.Cleanup(func() { l.Close() })
				busy = l.Addr().(*net.TCPAddr).Port
			} else {
				conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
				require.NoError(t, err)
				t.Cleanup(func() { conn.Close() })
				busy = conn.LocalAddr().(*net.UDPAddr).Port
			}

			requireAllocatorSkipsPort(t, busy)
		})
	}
}

func TestAllocatorSkipsIPv6WildcardListeners(t *testing.T) {
	// An IPv6-only listener on the wildcard address blocks the dual-stack
	// socket that frps binds on macOS. Skip when IPv6 is unavailable or when
	// the platform binds the wildcard probe on IPv4, where no conflict occurs.
	t.Run("tcp6", func(t *testing.T) {
		l, err := net.ListenTCP("tcp6", &net.TCPAddr{IP: net.IPv6zero})
		if err != nil {
			t.Skipf("IPv6 TCP wildcard bind unavailable: %v", err)
		}
		t.Cleanup(func() { l.Close() })
		busy := l.Addr().(*net.TCPAddr).Port

		probe, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(busy)))
		if err == nil {
			probe.Close()
			t.Skip("tcp wildcard bind succeeds alongside the IPv6-only listener")
		}
		requireAllocatorSkipsPort(t, busy)
	})

	t.Run("udp6", func(t *testing.T) {
		conn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6zero})
		if err != nil {
			t.Skipf("IPv6 UDP wildcard bind unavailable: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		busy := conn.LocalAddr().(*net.UDPAddr).Port

		addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort("0.0.0.0", strconv.Itoa(busy)))
		require.NoError(t, err)
		probe, err := net.ListenUDP("udp", addr)
		if err == nil {
			probe.Close()
			t.Skip("udp wildcard bind succeeds alongside the IPv6-only listener")
		}
		requireAllocatorSkipsPort(t, busy)
	})
}

func TestAllocatorSearchesPastBusyPorts(t *testing.T) {
	const busyCount = 41
	ports := NewAllocator(10000, 30000, 1, 0).GetConsecutive(busyCount + 2)
	require.Len(t, ports, busyCount+2)
	for _, p := range ports[:busyCount] {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		require.NoError(t, err)
		t.Cleanup(func() { l.Close() })
	}

	t.Run("named range", func(t *testing.T) {
		// Only the first free port is inside the requested range.
		free := ports[busyCount]
		pa := NewAllocator(ports[0]-1, free+1, 1, 0)
		name := GenName("range", WithRangePorts(ports[0], free))
		require.Equal(t, free, pa.GetByName(name))
		require.Zero(t, pa.GetByName(name))
		require.True(t, pa.used.HasAll(ports[:busyCount+1]...))
		require.ElementsMatch(t, []int{ports[0] - 1, free + 1}, pa.reserved.UnsortedList())
	})

	t.Run("consecutive", func(t *testing.T) {
		pa := NewAllocator(ports[0], ports[len(ports)-1], 1, 0)
		require.Equal(t, ports[busyCount:], pa.GetConsecutive(2))
		require.Nil(t, pa.GetConsecutive(2))
		for p := range pa.reserved {
			require.False(t, pa.reserved.Has(p+1), "candidate pair starting at %d was never probed", p)
		}
	})
}

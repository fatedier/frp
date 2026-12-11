package port

import (
	"net"
	"strconv"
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
		})
	}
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

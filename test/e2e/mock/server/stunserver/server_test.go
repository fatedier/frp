package stunserver

import (
	"net"
	"testing"
	"time"

	"github.com/fatedier/golib/net/stun"
	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/nathole"
)

func discover(t *testing.T, mapping Mapping) *nathole.NatFeature {
	t.Helper()
	s := New(mapping)
	require.NoError(t, s.Run())
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	addrs, local, err := nathole.Discover([]string{s.Addr()}, "127.0.0.1:0")
	require.NoError(t, err)
	require.Len(t, addrs, 2)
	if mapping == FilteredEasyNAT {
		require.Equal(t, s.Addr(), addrs[0])
	} else {
		require.Equal(t, local.String(), addrs[0])
	}
	feature, err := nathole.ClassifyNATFeature(addrs, nil)
	require.NoError(t, err)
	return feature
}

func TestDiscoveryAndModeSelection(t *testing.T) {
	analyzer := nathole.NewAnalyzer(time.Minute)
	easy := discover(t, EasyNAT)
	require.Equal(t, nathole.EasyNAT, easy.NatType)
	require.Equal(t, nathole.BehaviorNoChange, easy.Behavior)
	mode, _, _, _ := analyzer.GetRecommandBehaviors("easy", easy, easy)
	require.Equal(t, nathole.DetectMode0, mode)

	hard := discover(t, HardNAT)
	require.Equal(t, nathole.HardNAT, hard.NatType)
	require.Equal(t, nathole.BehaviorPortChanged, hard.Behavior)
	require.Greater(t, hard.PortsDifference, 5)
	require.False(t, hard.RegularPortsChange)
	filtered := discover(t, FilteredEasyNAT)
	require.Equal(t, nathole.EasyNAT, filtered.NatType)
	mode, _, proxy, visitor := analyzer.GetRecommandBehaviors("hard", hard, filtered)
	require.Equal(t, nathole.DetectMode2, mode)
	require.Equal(t, nathole.DetectRoleReceiver, proxy.Role)
	require.Equal(t, 256, proxy.ListenRandomPorts)
	require.Equal(t, nathole.DetectRoleSender, visitor.Role)
	require.Equal(t, 1000, visitor.PortsRandomNumber)
}

func TestOtherAddressAndShutdown(t *testing.T) {
	s := New(EasyNAT)
	require.NoError(t, s.Run())
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	primary, other := s.primary, s.other
	require.NotEqual(t, primary.LocalAddr(), other.LocalAddr())

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	client, err := stun.NewClient(conn)
	require.NoError(t, err)
	bind := func(addr *net.UDPAddr) *net.UDPAddr {
		t.Helper()
		tx, err := stun.NewBindingTransaction(addr)
		require.NoError(t, err)
		resp, err := client.Do(tx)
		require.NoError(t, err)
		require.Equal(t, conn.LocalAddr().String(), resp.MappedAddr.String())
		require.NotNil(t, resp.OtherAddr)
		return resp.OtherAddr
	}
	alternate := bind(primary.LocalAddr().(*net.UDPAddr))
	require.Equal(t, other.LocalAddr().String(), alternate.String())
	require.Equal(t, s.Addr(), bind(alternate).String())

	require.NoError(t, s.Close())
	for _, c := range []*net.UDPConn{primary, other} {
		require.ErrorIs(t, c.SetReadDeadline(time.Now()), net.ErrClosed)
	}
}

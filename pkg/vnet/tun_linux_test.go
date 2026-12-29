// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package vnet

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/tun"
)

func TestOpenTunLinuxSetupFailureClosesDevice(t *testing.T) {
	t.Run("invalid CIDR does not enumerate or call CreateTUN", func(t *testing.T) {
		for _, addr := range []string{"", "not-a-cidr", "10.0.0.1"} {
			findCalled := false
			createCalled := false
			dev, err := openTunWithOps(t.Context(), addr, linuxTunOps{
				findNextName: func(string) (string, error) {
					findCalled = true
					return "utun0", nil
				},
				createTUN: func(string, int) (tun.Device, error) {
					createCalled = true
					return &stubTunDevice{name: "utun0"}, nil
				},
			})
			require.Error(t, err)
			require.Nil(t, dev)
			require.False(t, findCalled)
			require.False(t, createCalled)
		}
	})

	t.Run("CreateTUN failure uses fallback name when enumeration fails", func(t *testing.T) {
		wantErr := errors.New("create failed")
		var gotName string
		dev, err := openTunWithOps(t.Context(), "10.0.0.1/24", linuxTunOps{
			findNextName: func(string) (string, error) {
				return "", errors.New("interfaces failed")
			},
			createTUN: func(name string, mtu int) (tun.Device, error) {
				gotName = name
				require.Equal(t, defaultMTU, mtu)
				return nil, wantErr
			},
		})
		require.ErrorIs(t, err, wantErr)
		require.Nil(t, dev)
		require.Equal(t, getFallbackTunName(baseTunName, "10.0.0.1/24"), gotName)
	})

	for _, tc := range []struct {
		name            string
		nameErr         error
		interfaceByName error
		linkByName      error
		addrAdd         error
		linkSetUp       error
		addRoutes       error
		wantErrText     string
	}{
		{name: "Name failure", nameErr: errors.New("name failed"), wantErrText: "name failed"},
		{name: "InterfaceByName failure", interfaceByName: errors.New("ifn failed"), wantErrText: "ifn failed"},
		{name: "LinkByName failure", linkByName: errors.New("link failed"), wantErrText: "link failed"},
		{name: "AddrAdd failure", addrAdd: errors.New("addr failed"), wantErrText: "addr failed"},
		{name: "LinkSetUp failure", linkSetUp: errors.New("up failed"), wantErrText: "up failed"},
		{name: "RouteReplace failure", addRoutes: errors.New("route failed"), wantErrText: "route failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubTunDevice{name: "utun3", nameErr: tc.nameErr}
			dev, err := openTunWithOps(t.Context(), "10.0.0.1/24", linuxTunOps{
				findNextName: func(string) (string, error) {
					return "utun3", nil
				},
				createTUN: func(string, int) (tun.Device, error) {
					return stub, nil
				},
				interfaceByName: func(string) (*net.Interface, error) {
					if tc.interfaceByName != nil {
						return nil, tc.interfaceByName
					}
					return &net.Interface{Index: 7, Name: "utun3"}, nil
				},
				linkByName: func(string) (netlink.Link, error) {
					if tc.linkByName != nil {
						return nil, tc.linkByName
					}
					return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 7, Name: "utun3"}}, nil
				},
				addrAdd: func(netlink.Link, *netlink.Addr) error {
					return tc.addrAdd
				},
				linkSetUp: func(netlink.Link) error {
					return tc.linkSetUp
				},
				addRoutes: func(*net.Interface, *net.IPNet) error {
					return tc.addRoutes
				},
			})
			require.ErrorContains(t, err, tc.wantErrText)
			require.Nil(t, dev)
			require.Equal(t, int32(1), stub.closeCount.Load())
		})
	}

	t.Run("success hands off open device", func(t *testing.T) {
		stub := &stubTunDevice{name: "utun3"}
		var (
			gotAddr  *netlink.Addr
			gotIfIdx int
			gotCIDR  string
			setUp    bool
		)
		dev, err := openTunWithOps(t.Context(), "10.0.0.1/24", linuxTunOps{
			findNextName: func(string) (string, error) {
				return "utun3", nil
			},
			createTUN: func(string, int) (tun.Device, error) {
				return stub, nil
			},
			interfaceByName: func(name string) (*net.Interface, error) {
				require.Equal(t, "utun3", name)
				return &net.Interface{Index: 7, Name: name}, nil
			},
			linkByName: func(name string) (netlink.Link, error) {
				require.Equal(t, "utun3", name)
				return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 7, Name: name}}, nil
			},
			addrAdd: func(_ netlink.Link, addr *netlink.Addr) error {
				gotAddr = addr
				return nil
			},
			linkSetUp: func(netlink.Link) error {
				setUp = true
				return nil
			},
			addRoutes: func(ifn *net.Interface, cidr *net.IPNet) error {
				gotIfIdx = ifn.Index
				gotCIDR = cidr.String()
				return nil
			},
		})
		require.NoError(t, err)
		require.Same(t, stub, dev)
		require.Equal(t, int32(0), stub.closeCount.Load())
		require.NotNil(t, gotAddr)
		require.Equal(t, "10.0.0.1/24", gotAddr.IPNet.String())
		require.True(t, setUp)
		require.Equal(t, 7, gotIfIdx)
		require.Equal(t, "10.0.0.0/24", gotCIDR)
	})
}

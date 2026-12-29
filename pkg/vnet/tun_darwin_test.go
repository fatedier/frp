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
	"golang.zx2c4.com/wireguard/tun"
)

func TestOpenTunDarwinSetupFailureClosesDevice(t *testing.T) {
	t.Run("invalid CIDR does not call CreateTUN", func(t *testing.T) {
		for _, addr := range []string{"", "not-a-cidr", "10.0.0.1"} {
			createCalled := false
			dev, err := openTunWithOps(t.Context(), addr, darwinTunOps{
				createTUN: func(string, int) (tun.Device, error) {
					createCalled = true
					return &stubTunDevice{name: "utun9"}, nil
				},
			})
			require.Error(t, err)
			require.Nil(t, dev)
			require.False(t, createCalled)
		}
	})

	t.Run("CreateTUN failure", func(t *testing.T) {
		wantErr := errors.New("create failed")
		dev, err := openTunWithOps(t.Context(), "10.0.0.1/24", darwinTunOps{
			createTUN: func(string, int) (tun.Device, error) {
				return nil, wantErr
			},
		})
		require.ErrorIs(t, err, wantErr)
		require.Nil(t, dev)
	})

	for _, tc := range []struct {
		name        string
		nameErr     error
		configureIf error
		addRoutes   error
		wantErrText string
	}{
		{name: "Name failure", nameErr: errors.New("name failed"), wantErrText: "name failed"},
		{name: "ifconfig failure", configureIf: errors.New("ifconfig failed"), wantErrText: "ifconfig failed"},
		{name: "route add failure", addRoutes: errors.New("route failed"), wantErrText: "route failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubTunDevice{name: "utun9", nameErr: tc.nameErr}
			dev, err := openTunWithOps(t.Context(), "10.0.0.1/24", darwinTunOps{
				createTUN: func(name string, mtu int) (tun.Device, error) {
					require.Equal(t, defaultTunName, name)
					require.Equal(t, defaultMTU, mtu)
					return stub, nil
				},
				configureIf: func(string, net.IP, net.IP, int) error {
					return tc.configureIf
				},
				addRoutes: func(string, []net.IPNet) error {
					return tc.addRoutes
				},
			})
			require.ErrorContains(t, err, tc.wantErrText)
			require.Nil(t, dev)
			require.Equal(t, int32(1), stub.closeCount.Load())
		})
	}

	t.Run("success hands off open device", func(t *testing.T) {
		stub := &stubTunDevice{name: "utun9"}
		var (
			gotIf     string
			gotIP     net.IP
			gotPeerIP net.IP
			gotMTU    int
			gotRoutes []net.IPNet
		)
		dev, err := openTunWithOps(t.Context(), "10.0.0.1/24", darwinTunOps{
			createTUN: func(string, int) (tun.Device, error) {
				return stub, nil
			},
			configureIf: func(name string, ip, peerIP net.IP, mtu int) error {
				gotIf, gotIP, gotPeerIP, gotMTU = name, ip, peerIP, mtu
				return nil
			},
			addRoutes: func(ifName string, routes []net.IPNet) error {
				require.Equal(t, "utun9", ifName)
				gotRoutes = routes
				return nil
			},
		})
		require.NoError(t, err)
		require.Same(t, stub, dev)
		require.Equal(t, int32(0), stub.closeCount.Load())
		require.Equal(t, "utun9", gotIf)
		require.Equal(t, "10.0.0.1", gotIP.String())
		require.Equal(t, "10.0.0.2", gotPeerIP.String())
		require.Equal(t, defaultMTU, gotMTU)
		require.Len(t, gotRoutes, 1)
		require.Equal(t, "10.0.0.0/24", gotRoutes[0].String())
	})
}

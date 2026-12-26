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

package visitor

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	libio "github.com/fatedier/golib/io"
	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	netpkg "github.com/fatedier/frp/pkg/util/net"
)

type visitorDeadlineConn struct {
	net.Conn
	writes []time.Time
	reads  []time.Time
}

func (c *visitorDeadlineConn) SetWriteDeadline(d time.Time) error {
	c.writes = append(c.writes, d)
	return c.Conn.SetWriteDeadline(d)
}

func (c *visitorDeadlineConn) SetReadDeadline(d time.Time) error {
	c.reads = append(c.reads, d)
	return c.Conn.SetReadDeadline(d)
}

func TestDialRawVisitorConnWriteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout int64
		block   bool
	}{
		{"blocked", 1, true},
		{"cleared", 1, false},
		{"zero", 0, false},
		{"negative", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				raw, peer := net.Pipe()
				defer raw.Close()
				defer peer.Close()
				conn := &visitorDeadlineConn{Conn: raw}
				v := &BaseVisitor{
					clientCfg: &v1.ClientCommonConfig{Transport: v1.ClientTransportConfig{DialServerTimeout: tc.timeout}},
					helper: &visitorHelperImpl{connectServerFn: func() (*msg.Conn, error) {
						return msg.NewConn(conn, msg.NewV1ReadWriter(conn)), nil
					}},
				}
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					_, err := v.dialRawVisitorConn(&v1.VisitorBaseConfig{ServerName: "test"})
					done <- err
				}()
				if tc.block {
					time.Sleep(time.Second)
					synctest.Wait()
					require.Len(t, done, 1)
					require.ErrorContains(t, <-done, os.ErrDeadlineExceeded.Error())
					require.Empty(t, conn.reads)
				} else {
					require.NoError(t, msg.ReadMsgInto(peer, &msg.NewVisitorConn{}))
					synctest.Wait()
				}
				if tc.timeout > 0 {
					require.Equal(t, []time.Time{start.Add(time.Second), {}}, conn.writes)
				} else {
					require.Empty(t, conn.writes)
				}
				if !tc.block {
					require.NoError(t, msg.WriteMsg(peer, &msg.NewVisitorConnResp{}))
					require.NoError(t, <-done)
					require.Equal(t, []time.Time{start.Add(10 * time.Second), {}}, conn.reads)
				}
			})
		})
	}
}

func TestVisitorEncryptionBlockReload(t *testing.T) {
	vm := NewManager(t.Context(), "", &v1.ClientCommonConfig{}, nil, nil, nil)
	defer vm.Close()
	for _, secret := range []string{"first-secret", "updated-secret"} {
		cfg := &v1.STCPVisitorConfig{}
		cfg.Name = "visitor"
		cfg.SecretKey = secret
		cfg.Transport.UseEncryption = true
		vm.UpdateAll([]v1.VisitorConfigurer{cfg})
		vm.mu.RLock()
		current := vm.visitors[cfg.Name]
		vm.mu.RUnlock()
		visitor := current.(*STCPVisitor)
		require.NotNil(t, visitor.encBlock)

		var buf bytes.Buffer
		raw := netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(&buf, &buf, nil), nil)
		conn, err := visitor.wrapVisitorConn(raw, visitor.cfg.GetBaseConfig())
		require.NoError(t, err)
		peer, err := netpkg.WithEncryptionConn(raw, []byte(secret))
		require.NoError(t, err)
		_, err = io.WriteString(conn, "visitor request")
		require.NoError(t, err)
		got := make([]byte, len("visitor request"))
		_, err = io.ReadFull(peer, got)
		require.NoError(t, err)
		require.Equal(t, "visitor request", string(got))
		_, err = io.WriteString(peer, "visitor response")
		require.NoError(t, err)
		got = make([]byte, len("visitor response"))
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		require.Equal(t, "visitor response", string(got))
		require.NoError(t, conn.Close())
	}
}

func TestManagerClosePreventsUpdateAllAndRetry(t *testing.T) {
	t.Run("close blocks UpdateAll and is idempotent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			vm := NewManager(t.Context(), "", &v1.ClientCommonConfig{}, nil, nil, nil)
			vm.Close()
			vm.Close()

			cfg := &v1.STCPVisitorConfig{
				VisitorBaseConfig: v1.VisitorBaseConfig{
					Name:       "v1",
					Type:       "stcp",
					BindPort:   -1,
					ServerName: "target",
				},
			}
			vm.UpdateAll([]v1.VisitorConfigurer{cfg})
			_, ok := vm.GetVisitorCfg("v1")
			require.False(t, ok)

			vm.mu.RLock()
			require.Empty(t, vm.cfgs)
			require.Empty(t, vm.visitors)
			vm.mu.RUnlock()
		})
	})

	t.Run("keepVisitorsRunning exits cleanly on Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			vm := NewManager(t.Context(), "", &v1.ClientCommonConfig{}, nil, nil, nil)
			vm.checkInterval = 10 * time.Millisecond

			// Out-of-range port fails net.Listen synchronously without DNS so keepVisitorsRunning retries inside synctest.
			cfg := &v1.STCPVisitorConfig{
				VisitorBaseConfig: v1.VisitorBaseConfig{
					Name:       "v-retry",
					Type:       "stcp",
					BindAddr:   "127.0.0.1",
					BindPort:   70000,
					ServerName: "target",
				},
			}
			vm.UpdateAll([]v1.VisitorConfigurer{cfg})
			time.Sleep(15 * time.Millisecond)
			synctest.Wait()

			vm.Close()
			vm.Close()
			synctest.Wait()

			_, ok := vm.GetVisitorCfg("v-retry")
			require.False(t, ok)
		})
	})

	t.Run("retry tick racing with Close never rebinds port", func(t *testing.T) {
		for range 20 {
			blocker, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			port := blocker.Addr().(*net.TCPAddr).Port

			vm := NewManager(t.Context(), "", &v1.ClientCommonConfig{}, nil, nil, nil)
			vm.checkInterval = time.Millisecond

			cfg := &v1.STCPVisitorConfig{
				VisitorBaseConfig: v1.VisitorBaseConfig{
					Name:       "v-port",
					Type:       "stcp",
					BindAddr:   "127.0.0.1",
					BindPort:   port,
					ServerName: "target",
				},
			}
			// Initial start fails while blocker holds the port, starting keepVisitorsRunning.
			vm.UpdateAll([]v1.VisitorConfigurer{cfg})

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				_ = blocker.Close()
			}()
			go func() {
				defer wg.Done()
				<-start
				vm.Close()
			}()
			go func() {
				defer wg.Done()
				<-start
				vm.UpdateAll([]v1.VisitorConfigurer{cfg})
			}()
			close(start)
			wg.Wait()

			_, ok := vm.GetVisitorCfg("v-port")
			require.False(t, ok)
			vm.mu.RLock()
			require.Empty(t, vm.visitors)
			vm.mu.RUnlock()

			// Give any in-flight tick goroutine a chance to run and verify port stays free.
			time.Sleep(3 * time.Millisecond)
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if ln != nil {
				_ = ln.Close()
			}
			require.NoError(t, err, "visitor port %d remained bound after Manager.Close", port)
		}
	})
}

type trackingVisitorDoneContext struct {
	context.Context
	doneCh    chan struct{}
	doneCalls atomic.Int32
}

func (c *trackingVisitorDoneContext) Done() <-chan struct{} {
	c.doneCalls.Add(1)
	return c.doneCh
}

func TestVisitorManagerStartFailureClosesVisitorAndCancelsChildContext(t *testing.T) {
	// Inside synctest, an uncanceled context.WithCancel attached to a non-cancelCtx
	// parent leaves a live propagateCancel goroutine and fails the test immediately.
	synctest.Test(t, func(t *testing.T) {
		parent := &trackingVisitorDoneContext{
			Context: context.Background(),
			doneCh:  make(chan struct{}),
		}
		clientCfg := &v1.ClientCommonConfig{}
		clientCfg.UDPPacketSize = 1500
		vm := NewManager(parent, "", clientCfg, nil, nil, nil)
		defer vm.Close()

		for _, cfg := range []v1.VisitorConfigurer{
			&v1.STCPVisitorConfig{
				VisitorBaseConfig: v1.VisitorBaseConfig{
					Name:       "v-stcp-badport",
					Type:       "stcp",
					BindAddr:   "127.0.0.1",
					BindPort:   70000,
					ServerName: "target",
					Plugin: v1.TypedVisitorPluginOptions{
						Type: v1.VisitorPluginVirtualNet,
						VisitorPluginOptions: &v1.VirtualNetVisitorPluginOptions{
							Type:          v1.VisitorPluginVirtualNet,
							DestinationIP: "10.0.0.2",
						},
					},
				},
			},
			&v1.XTCPVisitorConfig{
				VisitorBaseConfig: v1.VisitorBaseConfig{
					Name:       "v-xtcp-badport",
					Type:       "xtcp",
					BindAddr:   "127.0.0.1",
					BindPort:   70000,
					ServerName: "target",
					Plugin: v1.TypedVisitorPluginOptions{
						Type: v1.VisitorPluginVirtualNet,
						VisitorPluginOptions: &v1.VirtualNetVisitorPluginOptions{
							Type:          v1.VisitorPluginVirtualNet,
							DestinationIP: "10.0.0.3",
						},
					},
				},
				Protocol: "quic",
			},
			&v1.SUDPVisitorConfig{
				VisitorBaseConfig: v1.VisitorBaseConfig{
					Name:       "v-sudp-badport",
					Type:       "sudp",
					BindAddr:   "127.0.0.1",
					BindPort:   70000,
					ServerName: "target",
				},
			},
		} {
			vm.mu.Lock()
			err := vm.startVisitor(cfg)
			vm.mu.Unlock()
			require.Error(t, err)
		}

		vm.mu.RLock()
		require.Empty(t, vm.visitors)
		vm.mu.RUnlock()
		// Both VirtualNetPlugin instances created a cancelable child context
		// from parent and had it canceled by visitor.Close() on Run() failure.
		require.GreaterOrEqual(t, parent.doneCalls.Load(), int32(2))
		synctest.Wait()
	})
}

func TestVisitorStartFailureCleansUpAndRecoversAfterPortRelease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		isUDP   bool
		makeCfg func(port int) v1.VisitorConfigurer
	}{
		{
			name: "stcp",
			makeCfg: func(port int) v1.VisitorConfigurer {
				return &v1.STCPVisitorConfig{
					VisitorBaseConfig: v1.VisitorBaseConfig{
						Name:       "v-stcp-recover",
						Type:       "stcp",
						BindAddr:   "127.0.0.1",
						BindPort:   port,
						ServerName: "target",
						Plugin: v1.TypedVisitorPluginOptions{
							Type: v1.VisitorPluginVirtualNet,
							VisitorPluginOptions: &v1.VirtualNetVisitorPluginOptions{
								Type:          v1.VisitorPluginVirtualNet,
								DestinationIP: "10.0.0.2",
							},
						},
					},
				}
			},
		},
		{
			name: "xtcp",
			makeCfg: func(port int) v1.VisitorConfigurer {
				return &v1.XTCPVisitorConfig{
					VisitorBaseConfig: v1.VisitorBaseConfig{
						Name:       "v-xtcp-recover",
						Type:       "xtcp",
						BindAddr:   "127.0.0.1",
						BindPort:   port,
						ServerName: "target",
						Plugin: v1.TypedVisitorPluginOptions{
							Type: v1.VisitorPluginVirtualNet,
							VisitorPluginOptions: &v1.VirtualNetVisitorPluginOptions{
								Type:          v1.VisitorPluginVirtualNet,
								DestinationIP: "10.0.0.3",
							},
						},
					},
					Protocol: "quic",
				}
			},
		},
		{
			name:  "sudp",
			isUDP: true,
			makeCfg: func(port int) v1.VisitorConfigurer {
				return &v1.SUDPVisitorConfig{
					VisitorBaseConfig: v1.VisitorBaseConfig{
						Name:       "v-sudp-recover",
						Type:       "sudp",
						BindAddr:   "127.0.0.1",
						BindPort:   port,
						ServerName: "target",
					},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				blocker io.Closer
				port    int
			)
			if tc.isUDP {
				pc, err := net.ListenPacket("udp", "127.0.0.1:0")
				require.NoError(t, err)
				blocker = pc
				port = pc.LocalAddr().(*net.UDPAddr).Port
			} else {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				blocker = ln
				port = ln.Addr().(*net.TCPAddr).Port
			}
			t.Cleanup(func() { _ = blocker.Close() })

			cfg := tc.makeCfg(port)
			clientCfg := &v1.ClientCommonConfig{}
			clientCfg.UDPPacketSize = 1500

			// Direct Run() failure + Close() must be nil-safe, idempotent, and close internalLn.
			v, err := NewVisitor(t.Context(), cfg, clientCfg, &visitorHelperImpl{})
			require.NoError(t, err)
			require.Error(t, v.Run())
			v.Close()
			v.Close() // idempotent

			// XTCPVisitor without a plugin must not fork a child context on bind failure.
			if tc.name == "xtcp" {
				noPluginCtx := &trackingVisitorDoneContext{
					Context: t.Context(),
					doneCh:  make(chan struct{}),
				}
				t.Cleanup(func() { close(noPluginCtx.doneCh) })
				noPluginCfg := &v1.XTCPVisitorConfig{
					VisitorBaseConfig: v1.VisitorBaseConfig{
						Name:       "v-xtcp-no-plugin",
						Type:       "xtcp",
						BindAddr:   "127.0.0.1",
						BindPort:   port,
						ServerName: "target",
					},
					Protocol: "quic",
				}
				xv, err := NewVisitor(noPluginCtx, noPluginCfg, clientCfg, &visitorHelperImpl{})
				require.NoError(t, err)
				require.Error(t, xv.Run())
				require.Zero(t, noPluginCtx.doneCalls.Load(), "failed XTCPVisitor.Run must not allocate a child context")
				xv.Close()
			}

			// Through Manager: initial start fails and cleans up without registering;
			// releasing the port allows retry to succeed cleanly.
			vm := NewManager(t.Context(), "", clientCfg, nil, nil, nil)
			vm.checkInterval = 5 * time.Millisecond
			t.Cleanup(vm.Close)

			vm.UpdateAll([]v1.VisitorConfigurer{cfg})
			vm.mu.RLock()
			require.Empty(t, vm.visitors)
			vm.mu.RUnlock()

			require.NoError(t, blocker.Close())

			name := cfg.GetBaseConfig().Name
			require.Eventually(t, func() bool {
				vm.mu.RLock()
				_, ok := vm.visitors[name]
				vm.mu.RUnlock()
				return ok
			}, 2*time.Second, 5*time.Millisecond)

			vm.Close()
			vm.mu.RLock()
			require.Empty(t, vm.visitors)
			vm.mu.RUnlock()

			// Port must be released after Manager.Close.
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			if tc.isUDP {
				pc, err := net.ListenPacket("udp", addr)
				require.NoError(t, err)
				_ = pc.Close()
			} else {
				ln, err := net.Listen("tcp", addr)
				require.NoError(t, err)
				_ = ln.Close()
			}
		})
	}
}

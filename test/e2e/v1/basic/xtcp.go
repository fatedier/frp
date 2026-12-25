package basic

import (
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"

	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/mock/server/stunserver"
	"github.com/fatedier/frp/test/e2e/pkg/port"
	"github.com/fatedier/frp/test/e2e/pkg/request"
)

var _ = ginkgo.Describe("[Feature: XTCP]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()

	for _, test := range []struct {
		name     string
		protocol string
		mapping  stunserver.Mapping
		wantMode int
	}{
		{"QUIC", "quic", stunserver.EasyNAT, 0},
		{"KCP", "kcp", stunserver.EasyNAT, 0},
		{"QUIC with HardNAT and 256 random listeners", "quic", stunserver.HardNAT, 2},
	} {
		ginkgo.It("punches a hole and forwards TCP over "+test.name, func() {
			proxySTUN := stunserver.New(test.mapping)
			f.RunServer("", proxySTUN)
			visitorSTUN := proxySTUN
			if test.mapping == stunserver.HardNAT {
				// Keep the receiver's initial burst out of the delayed sender's UDP
				// queue. Its reply goes directly to the sender's real source port.
				visitorSTUN = stunserver.New(stunserver.FilteredEasyNAT)
				f.RunServer("", visitorSTUN)
			}

			bindPort := f.AllocPort()
			proxyConf := consts.DefaultClientConfig + fmt.Sprintf(`
			natHoleStunServer = %q
			[[proxies]]
			name = "echo"
			type = "xtcp"
			secretKey = "abc"
			localPort = {{ .%s }}
			natTraversal.disableAssistedAddrs = true
			`, proxySTUN.Addr(), framework.TCPEchoServerPort)
			visitorConf := consts.DefaultClientConfig + fmt.Sprintf(`
			natHoleStunServer = %q
			[[visitors]]
			name = "echo-visitor"
			type = "xtcp"
			serverName = "echo"
			secretKey = "abc"
			protocol = %q
			bindPort = %d
			natTraversal.disableAssistedAddrs = true
			`, visitorSTUN.Addr(), test.protocol, bindPort)

			server, clients := f.RunProcesses(consts.DefaultServerConfig, []string{proxyConf, visitorConf})
			proxy, visitor := clients[0], clients[1]
			framework.ExpectNoError(visitor.WaitForOutput("start visitor success", 1, 5*time.Second))
			framework.NewRequestExpect(f).
				RequestModify(func(r *request.Request) { r.Timeout(15 * time.Second) }).
				Port(bindPort).
				Ensure()

			success := fmt.Sprintf("report make hole success: true, mode %d,", test.wantMode)
			framework.ExpectNoError(server.WaitForOutput(success, 1, 5*time.Second))
			framework.ExpectNoError(proxy.WaitForOutput("establishing nat hole connection successful", 1, 5*time.Second))
			framework.ExpectContainSubstring(proxy.Output(), "protocol ["+test.protocol+"]")
			if test.mapping == stunserver.HardNAT {
				framework.ExpectEqual(server.CountOutput("report make hole success: true, mode 0,"), 0)
				framework.ExpectContainSubstring(proxy.Output(), "nat type: HardNAT, behavior: BehaviorPortChanged")
				framework.ExpectContainSubstring(proxy.Output(), "ListenRandomPorts:256")
				framework.ExpectEqual(proxy.CountOutput("listen random udp addr error"), 0)
				// With a single visitor candidate each bound socket sends one probe.
				framework.ExpectEqual(proxy.CountOutput("send sid message from "), 1+256)
				framework.ExpectNoError(visitor.WaitForOutput("SendRandomPorts:1000", 1, 5*time.Second))
			}
		})
	}

	ginkgo.It("Fallback To STCP", func() {
		serverConf := consts.DefaultServerConfig
		clientConf := consts.DefaultClientConfig

		bindPortName := port.GenName("XTCP")
		clientConf += fmt.Sprintf(`
			[[proxies]]
			name = "foo"
			type = "stcp"
			localPort = {{ .%s }}

			[[visitors]]
			name = "foo-visitor"
			type = "stcp"
			serverName = "foo"
			bindPort = -1

			[[visitors]]
			name = "bar-visitor"
			type = "xtcp"
			serverName = "bar"
			bindPort = {{ .%s }}
			keepTunnelOpen = true
			fallbackTo = "foo-visitor"
			fallbackTimeoutMs = 200
			`, framework.TCPEchoServerPort, bindPortName)

		f.RunProcesses(serverConf, []string{clientConf})
		framework.NewRequestExpect(f).
			RequestModify(func(r *request.Request) {
				r.Timeout(time.Second)
			}).
			PortName(bindPortName).
			Ensure()
	})
})

package features

import (
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
)

var _ = ginkgo.Describe("[Feature: Heartbeat]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()

	ginkgo.It("disable application layer heartbeat", func() {
		serverConf := consts.DefaultServerConfig + `
		bindAddr = "0.0.0.0"
		transport.heartbeatTimeout = -1
		transport.tcpMuxKeepaliveInterval = 2
		`

		remotePort := f.AllocPort()
		clientConf := fmt.Sprintf(`
		serverPort = {{ .%s }}
		log.level = "trace"
		transport.heartbeatInterval = -1
		transport.heartbeatTimeout = -1
		transport.tcpMuxKeepaliveInterval = 2

		[[proxies]]
		name = "tcp"
		type = "tcp"
		localPort = %d
		remotePort = %d
		`, consts.PortServerName, f.PortByName(framework.TCPEchoServerPort), remotePort)

		// run frps and frpc
		f.RunProcesses(serverConf, []string{clientConf})

		framework.NewRequestExpect(f).Protocol("tcp").Port(remotePort).Ensure()

		time.Sleep(5 * time.Second)
		framework.NewRequestExpect(f).Protocol("tcp").Port(remotePort).Ensure()
	})

	ginkgo.DescribeTable("server heartbeat timeout keeps clients that send no heartbeats", func(protocol string) {
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		quicBindPort = {{ .%s }}
		transport.heartbeatTimeout = 1
		`, consts.PortServerName)

		remotePort := f.AllocPort()
		clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
		transport.protocol = "%s"

		[[proxies]]
		name = "tcp"
		type = "tcp"
		localPort = %d
		remotePort = %d
		`, protocol, f.PortByName(framework.TCPEchoServerPort), remotePort)

		serverProcess, _ := f.RunProcesses(serverConf, []string{clientConf})
		framework.NewRequestExpect(f).Protocol("tcp").Port(remotePort).Ensure()

		time.Sleep(3 * time.Second)
		framework.NewRequestExpect(f).Protocol("tcp").Port(remotePort).Ensure()
		gomega.Expect(serverProcess.Output()).NotTo(gomega.ContainSubstring("heartbeat timeout"))
	},
		ginkgo.Entry("tcp", "tcp"),
		ginkgo.Entry("quic", "quic"),
	)
})

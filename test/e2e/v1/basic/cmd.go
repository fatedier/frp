package basic

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/pkg/process"
	"github.com/fatedier/frp/test/e2e/pkg/request"
)

const (
	ConfigValidStr = "syntax is ok"
)

var _ = ginkgo.Describe("[Feature: Cmd]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()

	ginkgo.Describe("Verify", func() {
		ginkgo.It("frps valid", func() {
			path := f.GenerateConfigFile(`
			bindAddr = "0.0.0.0"
			bindPort = 7000
			`)
			_, output, err := f.RunFrps("verify", "-c", path)
			framework.ExpectNoError(err)
			framework.ExpectTrue(strings.Contains(output, ConfigValidStr), "output: %s", output)
		})
		ginkgo.It("frps invalid", func() {
			path := f.GenerateConfigFile(`
			bindAddr = "0.0.0.0"
			bindPort = 70000
			`)
			_, output, err := f.RunFrps("verify", "-c", path)
			framework.ExpectNoError(err)
			framework.ExpectTrue(!strings.Contains(output, ConfigValidStr), "output: %s", output)
		})
		ginkgo.It("frpc valid", func() {
			path := f.GenerateConfigFile(`
			serverAddr = "0.0.0.0"
			serverPort = 7000
			`)
			_, output, err := f.RunFrpc("verify", "-c", path)
			framework.ExpectNoError(err)
			framework.ExpectTrue(strings.Contains(output, ConfigValidStr), "output: %s", output)
		})
		ginkgo.It("frpc invalid", func() {
			path := f.GenerateConfigFile(`
			serverAddr = "0.0.0.0"
			serverPort = 7000
			transport.protocol = "invalid"
			`)
			_, output, err := f.RunFrpc("verify", "-c", path)
			framework.ExpectNoError(err)
			framework.ExpectTrue(!strings.Contains(output, ConfigValidStr), "output: %s", output)
		})
	})

	ginkgo.Describe("Admin", func() {
		var (
			serverPort, adminPort, remotePort1 int
			clientCfgPath                      string
			clientProc                         *process.Process
		)

		clientConfig := func(name string, remotePort int) string {
			return fmt.Sprintf(`
			serverAddr = "127.0.0.1"
			serverPort = %d
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[[proxies]]
			name = %q
			type = "tcp"
			localPort = %d
			remotePort = %d
			`, serverPort, adminPort, name, f.PortByName(framework.TCPEchoServerPort), remotePort)
		}

		ginkgo.BeforeEach(func() {
			serverPort, adminPort, remotePort1 = f.AllocPort(), f.AllocPort(), f.AllocPort()
			serverCfgPath := f.GenerateConfigFile(fmt.Sprintf(`
			bindAddr = "127.0.0.1"
			bindPort = %d
			`, serverPort))
			f.StartFrpsAndWait(serverPort, "-c", serverCfgPath)
			clientCfgPath = f.GenerateConfigFile(clientConfig("proxy-1", remotePort1))
			clientProc = f.StartFrpcAndWait("proxy-1", "-c", clientCfgPath)
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))
		})

		waitForCleanExit := func(proc *process.Process) {
			ginkgo.GinkgoHelper()
			select {
			case <-proc.Done():
				framework.ExpectNoError(proc.ExitErr(), "frpc output: %s", proc.Output())
			case <-time.After(10 * time.Second):
				ginkgo.Fail("timed out waiting for frpc to exit: " + proc.Output())
			}
		}
		runAdmin := func(command string) string {
			ginkgo.GinkgoHelper()
			proc, _, err := f.StartFrpc(command, "-c", clientCfgPath)
			framework.ExpectNoError(err)
			waitForCleanExit(proc)
			return proc.Output()
		}

		ginkgo.It("frpc status reports the running proxy", func() {
			output := runAdmin("status")
			framework.ExpectContainSubstring(output, "proxy-1")
			framework.ExpectContainSubstring(output, "running")
		})

		ginkgo.It("frpc reload replaces the proxy in the running client", func() {
			framework.NewRequestExpect(f).Port(remotePort1).Ensure()
			remotePort2 := f.AllocPort()
			framework.ExpectNoError(os.WriteFile(clientCfgPath, []byte(clientConfig("proxy-2", remotePort2)), 0o600))

			framework.ExpectContainSubstring(runAdmin("reload"), "reload success")
			framework.ExpectTrue(!clientProc.Exited(), "frpc exited during reload")
			framework.ExpectNoError(clientProc.WaitForOutput("[proxy-2] start proxy success", 1, 5*time.Second))
			framework.ExpectNoError(framework.WaitForTCPUnreachable(fmt.Sprintf("127.0.0.1:%d", remotePort1), 100*time.Millisecond, 5*time.Second))
			framework.NewRequestExpect(f).Port(remotePort2).Ensure()
			framework.NewRequestExpect(f).Port(remotePort1).ExpectError(true).Ensure()
		})

		ginkgo.It("frpc stop shuts down the client and closes the proxy", func() {
			framework.ExpectContainSubstring(runAdmin("stop"), "stop success")
			waitForCleanExit(clientProc)
			framework.ExpectNoError(framework.WaitForTCPUnreachable(fmt.Sprintf("127.0.0.1:%d", remotePort1), 100*time.Millisecond, 5*time.Second))
		})
	})

	ginkgo.Describe("Single proxy", func() {
		ginkgo.It("TCP", func() {
			serverPort := f.AllocPort()
			f.StartFrpsAndWait(serverPort, "-t", "123", "-p", strconv.Itoa(serverPort))

			localPort := f.PortByName(framework.TCPEchoServerPort)
			remotePort := f.AllocPort()
			f.StartFrpcAndWait("tcp_test", "tcp", "-s", "127.0.0.1", "-P", strconv.Itoa(serverPort), "-t", "123", "-u", "test",
				"-l", strconv.Itoa(localPort), "-r", strconv.Itoa(remotePort), "-n", "tcp_test")

			framework.NewRequestExpect(f).Port(remotePort).Ensure()
		})

		ginkgo.It("UDP", func() {
			serverPort := f.AllocPort()
			f.StartFrpsAndWait(serverPort, "-t", "123", "-p", strconv.Itoa(serverPort))

			localPort := f.PortByName(framework.UDPEchoServerPort)
			remotePort := f.AllocPort()
			f.StartFrpcAndWait("udp_test", "udp", "-s", "127.0.0.1", "-P", strconv.Itoa(serverPort), "-t", "123", "-u", "test",
				"-l", strconv.Itoa(localPort), "-r", strconv.Itoa(remotePort), "-n", "udp_test")

			framework.NewRequestExpect(f).Protocol("udp").
				Port(remotePort).Ensure()
		})

		ginkgo.It("HTTP", func() {
			serverPort := f.AllocPort()
			vhostHTTPPort := f.AllocPort()
			f.StartFrpsAndWait(serverPort, "-t", "123", "-p", strconv.Itoa(serverPort), "--vhost-http-port", strconv.Itoa(vhostHTTPPort))

			f.StartFrpcAndWait("udp_test", "http", "-s", "127.0.0.1", "-P", strconv.Itoa(serverPort), "-t", "123", "-u", "test",
				"-n", "udp_test", "-l", strconv.Itoa(f.PortByName(framework.HTTPSimpleServerPort)),
				"--custom-domain", "test.example.com")

			framework.NewRequestExpect(f).Port(vhostHTTPPort).
				RequestModify(func(r *request.Request) {
					r.HTTP().HTTPHost("test.example.com")
				}).
				Ensure()
		})
	})
})

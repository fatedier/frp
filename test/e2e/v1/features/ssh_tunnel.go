package features

import (
	"crypto/ed25519"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	cryptossh "golang.org/x/crypto/ssh"

	"github.com/fatedier/frp/pkg/transport"
	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/mock/server/httpserver"
	"github.com/fatedier/frp/test/e2e/mock/server/streamserver"
	"github.com/fatedier/frp/test/e2e/pkg/process"
	"github.com/fatedier/frp/test/e2e/pkg/request"
	"github.com/fatedier/frp/test/e2e/pkg/ssh"
)

var _ = ginkgo.Describe("[Feature: SSH Tunnel]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()

	// Each frps runs one SSH virtual client. Its proxy name is generated
	// unless supplied by the command, so match the client readiness suffix.
	const tunnelReady = "] start proxy success"

	// Exercise both routes over the same public port while frp requires TLS.
	ginkgo.It("SSH passthrough shares bindPort with frpc", func() {
		// Use the existing SSH gateway as a real SSH backend on a separate port.
		backendPort, frpcProxyPort, sshProxyPort := f.AllocPort(), f.AllocPort(), f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		bindAddr = "127.0.0.1"
		sshPassthroughAddr = "127.0.0.1:%d"
		transport.tls.force = true
		sshTunnelGateway.bindPort = %d
		sshTunnelGateway.autoGenPrivateKeyPath = %q
		`, backendPort, backendPort, filepath.Join(f.TempDirectory, "autogen_ssh_key"))
		clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
		[[proxies]]
		name = "tcp"
		type = "tcp"
		localPort = {{ .%s }}
		remotePort = %d
		`, framework.TCPEchoServerPort, frpcProxyPort)
		server, _ := f.RunProcesses(serverConf, []string{clientConf})

		// Dial the same bindPort that frpc used to register its proxy.
		tc := ssh.NewTunnelClient(
			fmt.Sprintf("127.0.0.1:%d", f.PortByName(framework.TCPEchoServerPort)),
			fmt.Sprintf("127.0.0.1:%d", f.PortByName(consts.PortServerName)),
			fmt.Sprintf("tcp --remote-port %d", sshProxyPort),
		)
		defer tc.Close()
		framework.ExpectNoError(tc.Start())
		framework.ExpectNoError(server.WaitForOutput(tunnelReady, 1, 5*time.Second))
		framework.NewRequestExpect(f).Port(sshProxyPort).Ensure()
		framework.NewRequestExpect(f).Port(frpcProxyPort).Ensure()
	})

	ginkgo.It("tcp", func() {
		sshPort := f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		sshTunnelGateway.bindPort = %d
		sshTunnelGateway.autoGenPrivateKeyPath = %q
		`, sshPort, filepath.Join(f.TempDirectory, "autogen_ssh_key"))

		serverProcess, _ := f.RunProcesses(serverConf, nil)
		framework.ExpectNoError(framework.WaitForTCPReady(net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), 5*time.Second))

		localPort := f.PortByName(framework.TCPEchoServerPort)
		remotePort := f.AllocPort()
		tc := ssh.NewTunnelClient(
			fmt.Sprintf("127.0.0.1:%d", localPort),
			fmt.Sprintf("127.0.0.1:%d", sshPort),
			fmt.Sprintf("tcp --remote-port %d", remotePort),
		)
		framework.ExpectNoError(tc.Start())
		defer tc.Close()

		framework.ExpectNoError(serverProcess.WaitForOutput(tunnelReady, 1, 5*time.Second))
		framework.NewRequestExpect(f).Port(remotePort).Ensure()
	})

	ginkgo.Context("with sshTunnelGateway.authorizedKeysFile", func() {
		var (
			authorized    cryptossh.Signer
			serverProcess *process.Process
			sshAddr       string
			remotePort    int
		)

		newSigner := func() cryptossh.Signer {
			ginkgo.GinkgoHelper()
			_, key, err := ed25519.GenerateKey(nil)
			framework.ExpectNoError(err)
			signer, err := cryptossh.NewSignerFromKey(key)
			framework.ExpectNoError(err)
			return signer
		}

		ginkgo.BeforeEach(func() {
			authorized = newSigner()
			keysFile := f.WriteTempFile("authorized_keys", string(cryptossh.MarshalAuthorizedKey(authorized.PublicKey())))
			hostKeyPath := filepath.Join(f.TempDirectory, "autogen_ssh_key")
			sshPort := f.AllocPort()
			sshAddr = fmt.Sprintf("127.0.0.1:%d", sshPort)
			remotePort = f.AllocPort()
			serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
			sshTunnelGateway.bindPort = %d
			sshTunnelGateway.autoGenPrivateKeyPath = %q
			sshTunnelGateway.authorizedKeysFile = %q
			`, sshPort, hostKeyPath, keysFile)

			serverProcess, _ = f.RunProcesses(serverConf, nil)
			framework.ExpectNoError(framework.WaitForTCPReady(sshAddr, 5*time.Second))
			gomega.Expect(hostKeyPath).To(gomega.BeARegularFile())
		})

		newClient := func(opts ...ssh.TunnelClientOption) *ssh.TunnelClient {
			return ssh.NewTunnelClient(
				fmt.Sprintf("127.0.0.1:%d", f.PortByName(framework.TCPEchoServerPort)),
				sshAddr, fmt.Sprintf("tcp --remote-port %d", remotePort), opts...,
			)
		}

		ginkgo.It("forwards TCP traffic with an authorized key", func() {
			tc := newClient(ssh.WithAuthMethods(cryptossh.PublicKeys(authorized)))
			defer tc.Close()
			framework.ExpectNoError(tc.Start())
			framework.ExpectNoError(serverProcess.WaitForOutput(tunnelReady, 1, 5*time.Second))
			framework.NewRequestExpect(f).Port(remotePort).Ensure()
		})

		ginkgo.It("rejects an unauthorized key", func() {
			tc := newClient(ssh.WithAuthMethods(cryptossh.PublicKeys(newSigner())))
			defer tc.Close()
			gomega.Expect(tc.Start()).To(gomega.MatchError(gomega.ContainSubstring("unable to authenticate")))
		})

		ginkgo.It("rejects anonymous clients", func() {
			tc := newClient()
			defer tc.Close()
			gomega.Expect(tc.Start()).To(gomega.MatchError(gomega.ContainSubstring("unable to authenticate")))
		})
	})

	ginkgo.It("http", func() {
		sshPort := f.AllocPort()
		vhostPort := f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		vhostHTTPPort = %d
		sshTunnelGateway.bindPort = %d
		sshTunnelGateway.autoGenPrivateKeyPath = %q
		`, vhostPort, sshPort, filepath.Join(f.TempDirectory, "autogen_ssh_key"))

		serverProcess, _ := f.RunProcesses(serverConf, nil)
		framework.ExpectNoError(framework.WaitForTCPReady(net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), 5*time.Second))

		localPort := f.PortByName(framework.HTTPSimpleServerPort)
		tc := ssh.NewTunnelClient(
			fmt.Sprintf("127.0.0.1:%d", localPort),
			fmt.Sprintf("127.0.0.1:%d", sshPort),
			"http --custom-domain test.example.com",
		)
		framework.ExpectNoError(tc.Start())
		defer tc.Close()

		framework.ExpectNoError(serverProcess.WaitForOutput(tunnelReady, 1, 5*time.Second))
		framework.NewRequestExpect(f).Port(vhostPort).
			RequestModify(func(r *request.Request) {
				r.HTTP().HTTPHost("test.example.com")
			}).
			Ensure()
	})

	ginkgo.It("https", func() {
		sshPort := f.AllocPort()
		vhostPort := f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		vhostHTTPSPort = %d
		sshTunnelGateway.bindPort = %d
		sshTunnelGateway.autoGenPrivateKeyPath = %q
		`, vhostPort, sshPort, filepath.Join(f.TempDirectory, "autogen_ssh_key"))

		serverProcess, _ := f.RunProcesses(serverConf, nil)
		framework.ExpectNoError(framework.WaitForTCPReady(net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), 5*time.Second))

		localPort := f.AllocPort()
		testDomain := "test.example.com"
		tc := ssh.NewTunnelClient(
			fmt.Sprintf("127.0.0.1:%d", localPort),
			fmt.Sprintf("127.0.0.1:%d", sshPort),
			fmt.Sprintf("https --custom-domain %s", testDomain),
		)
		framework.ExpectNoError(tc.Start())
		defer tc.Close()

		certFile, keyFile, clientTLS := setupServerTLS(f, testDomain)
		tlsConfig, err := transport.NewServerTLSConfig(certFile, keyFile, "")
		framework.ExpectNoError(err)
		localServer := httpserver.New(
			httpserver.WithBindPort(localPort),
			httpserver.WithTLSConfig(tlsConfig),
			httpserver.WithResponse([]byte("test")),
		)
		f.RunServer("", localServer)

		framework.ExpectNoError(serverProcess.WaitForOutput(tunnelReady, 1, 5*time.Second))
		framework.NewRequestExpect(f).
			Port(vhostPort).
			RequestModify(func(r *request.Request) {
				r.HTTPS().HTTPHost(testDomain).TLSConfig(clientTLS)
			}).
			ExpectResp([]byte("test")).
			Ensure()
	})

	ginkgo.It("tcpmux", func() {
		sshPort := f.AllocPort()
		tcpmuxPort := f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		tcpmuxHTTPConnectPort = %d
		sshTunnelGateway.bindPort = %d
		sshTunnelGateway.autoGenPrivateKeyPath = %q
		`, tcpmuxPort, sshPort, filepath.Join(f.TempDirectory, "autogen_ssh_key"))

		serverProcess, _ := f.RunProcesses(serverConf, nil)
		framework.ExpectNoError(framework.WaitForTCPReady(net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), 5*time.Second))

		localPort := f.AllocPort()
		testDomain := "test.example.com"
		tc := ssh.NewTunnelClient(
			fmt.Sprintf("127.0.0.1:%d", localPort),
			fmt.Sprintf("127.0.0.1:%d", sshPort),
			fmt.Sprintf("tcpmux --mux=httpconnect --custom-domain %s", testDomain),
		)
		framework.ExpectNoError(tc.Start())
		defer tc.Close()

		localServer := streamserver.New(
			streamserver.TCP,
			streamserver.WithBindPort(localPort),
			streamserver.WithRespContent([]byte("test")),
		)
		f.RunServer("", localServer)

		framework.ExpectNoError(serverProcess.WaitForOutput(tunnelReady, 1, 5*time.Second))
		// Request without HTTP connect should get error
		framework.NewRequestExpect(f).
			Port(tcpmuxPort).
			ExpectError(true).
			Explain("request without HTTP connect expect error").
			Ensure()

		proxyURL := fmt.Sprintf("http://127.0.0.1:%d", tcpmuxPort)
		// Request with incorrect connect hostname
		framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
			r.Addr("invalid").Proxy(proxyURL)
		}).ExpectError(true).Explain("request without HTTP connect expect error").Ensure()

		// Request with correct connect hostname
		framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
			r.Addr(testDomain).Proxy(proxyURL)
		}).ExpectResp([]byte("test")).Ensure()
	})

	ginkgo.It("stcp", func() {
		sshPort := f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		sshTunnelGateway.bindPort = %d
		sshTunnelGateway.autoGenPrivateKeyPath = %q
		`, sshPort, filepath.Join(f.TempDirectory, "autogen_ssh_key"))

		bindPort := f.AllocPort()
		visitorConf := consts.DefaultClientConfig + fmt.Sprintf(`
        [[visitors]]
		name = "stcp-test-visitor"
		type = "stcp"
		serverName = "stcp-test"
		secretKey = "abcdefg"
		bindPort = %d
		`, bindPort)

		serverProcess, _ := f.RunProcesses(serverConf, []string{visitorConf})
		framework.ExpectNoError(framework.WaitForTCPReady(net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), 5*time.Second))

		localPort := f.PortByName(framework.TCPEchoServerPort)
		tc := ssh.NewTunnelClient(
			fmt.Sprintf("127.0.0.1:%d", localPort),
			fmt.Sprintf("127.0.0.1:%d", sshPort),
			"stcp -n stcp-test --sk=abcdefg --allow-users=\"*\"",
		)
		framework.ExpectNoError(tc.Start())
		defer tc.Close()

		framework.ExpectNoError(serverProcess.WaitForOutput("[stcp-test] start proxy success", 1, 5*time.Second))

		framework.NewRequestExpect(f).
			Port(bindPort).
			Ensure()
	})
})

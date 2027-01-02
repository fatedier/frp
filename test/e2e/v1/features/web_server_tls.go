package features

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	httppkg "github.com/fatedier/frp/pkg/util/http"
	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/pkg/cert"
)

func setupServerTLS(f *framework.Framework, host string) (certFile, keyFile string, clientTLS *tls.Config) {
	ginkgo.GinkgoHelper()
	artifacts, err := (&cert.SelfSignedCertGenerator{}).Generate(host)
	framework.ExpectNoError(err)
	certFile = f.WriteTempFile("server.crt", string(artifacts.Cert))
	keyFile = f.WriteTempFile("server.key", string(artifacts.Key))
	roots := x509.NewCertPool()
	framework.ExpectTrue(roots.AppendCertsFromPEM(artifacts.CACert))
	return certFile, keyFile, &tls.Config{RootCAs: roots, ServerName: host}
}

func expectTLSAndBasicAuth(port int, path string, clientTLS *tls.Config) {
	ginkgo.GinkgoHelper()
	framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second))

	resp, err := framework.NewRequest().HTTPS().Port(port).HTTPPath(path).Body(nil).TLSConfig(clientTLS).Do()
	framework.ExpectNoError(err)
	framework.ExpectEqual(resp.Code, http.StatusUnauthorized)

	resp, err = framework.NewRequest().HTTP().Port(port).HTTPPath(path).Body(nil).Do()
	if err == nil {
		framework.ExpectEqual(resp.Code, http.StatusBadRequest)
		framework.ExpectContainSubstring(string(resp.Content), "Client sent an HTTP request to an HTTPS server")
	}
}

var _ = ginkgo.Describe("[Feature: Web Server TLS]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()
	var (
		port      int
		webConfig string
		clientTLS *tls.Config
	)

	ginkgo.BeforeEach(func() {
		port = f.AllocPort()
		var certFile, keyFile string
		certFile, keyFile, clientTLS = setupServerTLS(f, "127.0.0.1")
		webConfig = fmt.Sprintf(`
webServer.addr = "127.0.0.1"
webServer.port = %d
webServer.user = "admin"
webServer.password = "admin-secret"
webServer.tls.certFile = %q
webServer.tls.keyFile = %q
`, port, certFile, keyFile)
	})

	get := func(path string) []byte {
		ginkgo.GinkgoHelper()
		expectTLSAndBasicAuth(port, path, clientTLS)
		resp, err := framework.NewRequest().HTTPS().Port(port).HTTPPath(path).Body(nil).
			TLSConfig(clientTLS).HTTPAuth("admin", "admin-secret").Do()
		framework.ExpectNoError(err)
		framework.ExpectEqual(resp.Code, http.StatusOK)
		return resp.Content
	}

	ginkgo.It("serves frps system info over authenticated HTTPS", func() {
		f.RunProcesses(consts.DefaultServerConfig+webConfig, nil)
		var envelope httppkg.V2Response
		framework.ExpectNoError(json.Unmarshal(get("/api/v2/system/info"), &envelope))
		framework.ExpectEqual(envelope.Code, http.StatusOK)
		framework.ExpectEqual(envelope.Msg, "success")
	})

	ginkgo.It("serves frpc status over authenticated HTTPS", func() {
		f.RunProcesses(consts.DefaultServerConfig, []string{consts.DefaultClientConfig + webConfig})
		get("/api/status")
	})

	ginkgo.It("uses renewed certificates without a restart", func() {
		certFile, keyFile := f.TempDirectory+"/server.crt", f.TempDirectory+"/server.key"
		serverConfig := consts.DefaultServerConfig + webConfig + fmt.Sprintf(`
transport.tls.certFile = %q
transport.tls.keyFile = %q
`, certFile, keyFile)
		f.RunProcesses(serverConfig, nil)
		get("/api/serverinfo")

		_, _, renewedTLS := setupServerTLS(f, "127.0.0.1")
		for _, port := range []int{port, f.PortByName(consts.PortServerName)} {
			gomega.Eventually(func() error {
				conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), renewedTLS)
				if err != nil {
					return err
				}
				return conn.Close()
			}, 20*time.Second, 200*time.Millisecond).Should(gomega.Succeed())
		}
	})
})

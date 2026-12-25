package features

import (
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
)

var _ = ginkgo.Describe("[Feature: Monitor]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()

	ginkgo.It("Prometheus metrics", func() {
		dashboardPort := f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		enablePrometheus = true
		webServer.addr = "0.0.0.0"
		webServer.port = %d
		`, dashboardPort)

		clientConf := consts.DefaultClientConfig
		remotePort := f.AllocPort()
		clientConf += fmt.Sprintf(`
		[[proxies]]
		name = "tcp"
		type = "tcp"
		localPort = {{ .%s }}
		remotePort = %d
		`, framework.TCPEchoServerPort, remotePort)

		f.RunProcesses(serverConf, []string{clientConf})

		framework.NewRequestExpect(f).Port(remotePort).Ensure()

		// Registration creates a zero-valued counter before the echo traffic is recorded.
		trafficIn := regexp.MustCompile(`(?m)^frp_server_traffic_in\{[^}]+\} [1-9][0-9]*$`)
		gomega.Eventually(func() bool {
			resp, err := framework.NewRequest().HTTP().Port(dashboardPort).HTTPPath("/metrics").Do()
			return err == nil && resp.Code == http.StatusOK && trafficIn.Match(resp.Content)
		}, 5*time.Second, 50*time.Millisecond).Should(gomega.BeTrue())
	})
})

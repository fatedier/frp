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

var _ = ginkgo.Describe("[Legacy] [Feature: Monitor]", ginkgo.Label("legacy"), func() {
	f := framework.NewDefaultFramework()

	ginkgo.It("Prometheus metrics", func() {
		dashboardPort := f.AllocPort()
		serverConf := consts.LegacyDefaultServerConfig + fmt.Sprintf(`
		enable_prometheus = true
		dashboard_addr = 0.0.0.0
		dashboard_port = %d
		`, dashboardPort)

		clientConf := consts.LegacyDefaultClientConfig
		remotePort := f.AllocPort()
		clientConf += fmt.Sprintf(`
		[tcp]
		type = tcp
		local_port = {{ .%s }}
		remote_port = %d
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

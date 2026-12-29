package features

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/fatedier/frp/server/http/model"
	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/pkg/process"
)

var _ = ginkgo.Describe("[Feature: APIv2]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()
	const (
		tcpName = "alice.echo/tcp"
		udpName = "bob.echo-udp"
	)
	tcpPath := "/api/v2/proxies/" + url.PathEscape(tcpName)
	var (
		webPort, remotePort int
		tcpClient           *process.Process
	)

	ginkgo.BeforeEach(func() {
		webPort, remotePort = f.AllocPort(), f.AllocPort()
		serverConf := consts.DefaultServerConfig + fmt.Sprintf(`
		webServer.addr = "127.0.0.1"
		webServer.port = %d
		webServer.user = "admin"
		webServer.password = "admin-secret"
		`, webPort)
		tcpConf := consts.DefaultClientConfig + fmt.Sprintf(`
		user = "alice"
		clientID = "client/a"

		[[proxies]]
		name = "echo/tcp"
		type = "tcp"
		localPort = %d
		remotePort = %d
		`, f.PortByName(framework.TCPEchoServerPort), remotePort)
		udpConf := consts.DefaultClientConfig + fmt.Sprintf(`
		user = "bob"
		clientID = "client-b"

		[[proxies]]
		name = "echo-udp"
		type = "udp"
		localPort = %d
		remotePort = %d
		`, f.PortByName(framework.UDPEchoServerPort), f.AllocPort())

		_, clients := f.RunProcesses(serverConf, []string{tcpConf, udpConf})
		tcpClient = clients[0]
		framework.ExpectNoError(tcpClient.WaitForOutput("[echo/tcp] start proxy success", 1, 5*time.Second))
		framework.ExpectNoError(clients[1].WaitForOutput("[echo-udp] start proxy success", 1, 5*time.Second))
		framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", webPort), 5*time.Second))
	})

	checkResponse := func(g gomega.Gomega, method, path string, code int, data any) {
		ginkgo.GinkgoHelper()
		r := framework.NewRequest().HTTP().Port(webPort).HTTPParams(method, "", path, nil).Body(nil)
		resp, err := r.HTTPAuth("admin", "admin-secret").Do()
		g.Expect(err).NotTo(gomega.HaveOccurred(), "%s %s", method, path)
		g.Expect(resp.Code).To(gomega.Equal(code), "%s %s: %s", method, path, resp.Content)

		var envelope struct {
			Code int             `json:"code"`
			Msg  string          `json:"msg"`
			Data json.RawMessage `json:"data"`
		}
		g.Expect(json.Unmarshal(resp.Content, &envelope)).To(gomega.Succeed(), path)
		g.Expect(envelope.Code).To(gomega.Equal(code), path)
		if code != http.StatusOK {
			g.Expect(string(envelope.Data)).To(gomega.Equal("null"), path)
			return
		}
		g.Expect(envelope.Msg).To(gomega.Equal("success"), path)
		g.Expect(json.Unmarshal(envelope.Data, data)).To(gomega.Succeed(), path)
	}
	get := func(path string, data any) {
		ginkgo.GinkgoHelper()
		checkResponse(gomega.Default, http.MethodGet, path, http.StatusOK, data)
	}

	ginkgo.It("requires basic auth and reports system and per-user counts", func() {
		const path = "/api/v2/system/info"
		unauthenticated := framework.NewRequest().HTTP().Port(webPort).HTTPPath(path).Body(nil)
		framework.NewRequestExpect(f).Request(unauthenticated).Ensure(framework.ExpectResponseCode(http.StatusUnauthorized))

		var info model.V2SystemInfoResp
		get(path, &info)
		framework.ExpectNotEqual(info.Version, "")
		framework.ExpectEqual(info.Config.BindPort, f.PortByName(consts.PortServerName))
		gomega.Expect(info.Status.ClientCounts).To(gomega.BeNumerically(">=", 2))
		framework.ExpectEqual(info.Status.ProxyTypeCounts["tcp"], int64(1))
		framework.ExpectEqual(info.Status.ProxyTypeCounts["udp"], int64(1))

		var users model.V2PageResp[model.V2UserResp]
		get("/api/v2/users", &users)
		framework.ExpectEqual(users.Total, 2)
		gomega.Expect(users.Items).To(gomega.ConsistOf(
			model.V2UserResp{User: "alice", ClientCount: 1, ProxyCount: 1},
			model.V2UserResp{User: "bob", ClientCount: 1, ProxyCount: 1},
		))
	})

	ginkgo.It("lists and filters clients and looks up their encoded keys", func() {
		var clients model.V2PageResp[model.ClientInfoResp]
		get("/api/v2/clients", &clients)
		framework.ExpectEqual(clients.Total, 2)
		framework.ExpectEqual(len(clients.Items), 2)
		ids := make(map[string]string)
		for _, client := range clients.Items {
			ids[client.User] = client.ClientID
			framework.ExpectEqual(client.Key, client.User+"."+client.ClientID)
			framework.ExpectTrue(client.Online)

			var detail model.V2ClientDetailResp
			get("/api/v2/clients/"+url.PathEscape(client.Key), &detail)
			framework.ExpectEqual(detail.Key, client.Key)
			framework.ExpectEqual(detail.User, client.User)
			framework.ExpectEqual(detail.ClientID, client.ClientID)
			framework.ExpectTrue(detail.Online)
			framework.ExpectEqual(detail.Status.State, "online")
			framework.ExpectEqual(detail.Status.ProxyCount, int64(1))
		}
		framework.ExpectEqual(ids, map[string]string{"alice": "client/a", "bob": "client-b"})

		var filtered model.V2PageResp[model.ClientInfoResp]
		get("/api/v2/clients?user=alice&status=online", &filtered)
		framework.ExpectEqual(filtered.Total, 1)
		framework.ExpectEqual(len(filtered.Items), 1)
		framework.ExpectEqual(filtered.Items[0].Key, "alice.client/a")
		framework.ExpectTrue(filtered.Items[0].Online)
	})

	ginkgo.It("filters and paginates proxies and reports the active TCP port", func() {
		for _, tc := range []struct{ query, name, user, proxyType string }{
			{"type=tcp", tcpName, "alice", "tcp"},
			{"type=udp", udpName, "bob", "udp"},
			{"user=bob", udpName, "bob", "udp"},
		} {
			var proxies model.V2PageResp[model.V2ProxyResp]
			get("/api/v2/proxies?"+tc.query, &proxies)
			framework.ExpectEqual(proxies.Total, 1, tc.query)
			framework.ExpectEqual(len(proxies.Items), 1, tc.query)
			proxy := proxies.Items[0]
			framework.ExpectEqual(proxy.Name, tc.name, tc.query)
			framework.ExpectEqual(proxy.User, tc.user, tc.query)
			framework.ExpectEqual(proxy.Spec.Type, tc.proxyType, tc.query)
		}

		names := make([]string, 0, 2)
		for _, page := range []int{1, 2} {
			var proxies model.V2PageResp[model.V2ProxyResp]
			get(fmt.Sprintf("/api/v2/proxies?page=%d&pageSize=1", page), &proxies)
			framework.ExpectEqual(proxies.Total, 2)
			framework.ExpectEqual(proxies.Page, page)
			framework.ExpectEqual(proxies.PageSize, 1)
			framework.ExpectEqual(len(proxies.Items), 1)
			names = append(names, proxies.Items[0].Name)
		}
		gomega.Expect(names).To(gomega.ConsistOf(tcpName, udpName))

		var detail model.V2ProxyResp
		get(tcpPath, &detail)
		framework.ExpectEqual(detail.Name, tcpName)
		framework.ExpectEqual(detail.User, "alice")
		framework.ExpectEqual(detail.Spec.Type, "tcp")
		gomega.Expect(detail.Spec.TCP).NotTo(gomega.BeNil())
		gomega.Expect(detail.Spec.TCP.RemotePort).To(gomega.HaveValue(gomega.Equal(remotePort)))
		framework.ExpectEqual(detail.Status.State, "online")
	})

	ginkgo.It("records TCP echo traffic in the latest day of the seven-day history", func() {
		framework.NewRequestExpect(f).Port(remotePort).Ensure()
		gomega.Eventually(func(g gomega.Gomega) {
			var traffic model.V2ProxyTrafficResp
			checkResponse(g, http.MethodGet, tcpPath+"/traffic", http.StatusOK, &traffic)
			g.Expect(traffic.Name).To(gomega.Equal(tcpName))
			g.Expect(traffic.Unit).To(gomega.Equal("bytes"))
			g.Expect(traffic.Granularity).To(gomega.Equal("day"))
			g.Expect(traffic.History).To(gomega.HaveLen(7))
			today := traffic.History[len(traffic.History)-1]
			g.Expect(today.TrafficIn).To(gomega.BeNumerically(">", 0))
			g.Expect(today.TrafficOut).To(gomega.BeNumerically(">", 0))
		}, 5*time.Second, 50*time.Millisecond).Should(gomega.Succeed())
	})

	ginkgo.It("prunes offline proxies and keeps the online proxy", func() {
		_ = tcpClient.Stop()
		gomega.Eventually(func(g gomega.Gomega) {
			var proxy model.V2ProxyResp
			checkResponse(g, http.MethodGet, tcpPath, http.StatusOK, &proxy)
			g.Expect(proxy.Status.State).To(gomega.Equal("offline"))

			var online model.V2PageResp[model.ClientInfoResp]
			checkResponse(g, http.MethodGet, "/api/v2/clients?status=online", http.StatusOK, &online)
			g.Expect(online.Items).To(gomega.HaveLen(1))
			g.Expect(online.Items[0].Key).To(gomega.Equal("bob.client-b"))
		}, 5*time.Second, 50*time.Millisecond).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			var prune model.V2SystemPruneResp
			checkResponse(g, http.MethodPost, "/api/v2/system/prune?type=offline_proxies", http.StatusOK, &prune)
			g.Expect(prune.Type).To(gomega.Equal("offline_proxies"))
			g.Expect(prune.Cleared).To(gomega.BeNumerically(">=", 1))
		}, 5*time.Second, 50*time.Millisecond).Should(gomega.Succeed())
		checkResponse(gomega.Default, http.MethodGet, tcpPath, http.StatusNotFound, nil)

		var remaining model.V2ProxyResp
		get("/api/v2/proxies/"+url.PathEscape(udpName), &remaining)
		framework.ExpectEqual(remaining.Status.State, "online")
	})

	ginkgo.It("returns error envelopes for invalid types and missing resources", func() {
		checkResponse(gomega.Default, http.MethodGet, "/api/v2/proxies?type=invalid", http.StatusBadRequest, nil)
		checkResponse(gomega.Default, http.MethodPost, "/api/v2/system/prune?type=invalid", http.StatusBadRequest, nil)
		for _, path := range []string{
			"/api/v2/clients/nonexistent",
			"/api/v2/proxies/nonexistent",
			"/api/v2/proxies/nonexistent/traffic",
		} {
			checkResponse(gomega.Default, http.MethodGet, path, http.StatusNotFound, nil)
		}
	})
})

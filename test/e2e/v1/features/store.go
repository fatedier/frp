package features

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"github.com/fatedier/frp/client/http/model"
	"github.com/fatedier/frp/test/e2e/framework"
	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/pkg/process"
	"github.com/fatedier/frp/test/e2e/pkg/request"
)

var _ = ginkgo.Describe("[Feature: Store]", ginkgo.Label("v1"), func() {
	f := framework.NewDefaultFramework()

	ginkgo.Describe("Store API", func() {
		const proxyStarted = "[test-tcp] start proxy success"

		ginkgo.It("create proxy via API and verify connection", func() {
			adminPort := f.AllocPort()
			remotePort := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[store]
			path = "%s/store.json"
			`, adminPort, f.TempDirectory)

			_, clientProcesses := f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			proxyConfig := map[string]any{
				"name": "test-tcp",
				"type": "tcp",
				"tcp": map[string]any{
					"localIP":    "127.0.0.1",
					"localPort":  f.PortByName(framework.TCPEchoServerPort),
					"remotePort": remotePort,
				},
			}
			proxyBody, _ := json.Marshal(proxyConfig)

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies").HTTPParams("POST", "", "/api/store/proxies", map[string]string{
					"Content-Type": "application/json",
				}).Body(proxyBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			framework.ExpectNoError(clientProcesses[0].WaitForOutput(proxyStarted, 1, 5*time.Second))

			framework.NewRequestExpect(f).Port(remotePort).Ensure()
		})

		ginkgo.It("update proxy via API", func() {
			adminPort := f.AllocPort()
			remotePort1 := f.AllocPort()
			remotePort2 := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[store]
			path = "%s/store.json"
			`, adminPort, f.TempDirectory)

			_, clientProcesses := f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			proxyConfig := map[string]any{
				"name": "test-tcp",
				"type": "tcp",
				"tcp": map[string]any{
					"localIP":    "127.0.0.1",
					"localPort":  f.PortByName(framework.TCPEchoServerPort),
					"remotePort": remotePort1,
				},
			}
			proxyBody, _ := json.Marshal(proxyConfig)

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies").HTTPParams("POST", "", "/api/store/proxies", map[string]string{
					"Content-Type": "application/json",
				}).Body(proxyBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			framework.ExpectNoError(clientProcesses[0].WaitForOutput(proxyStarted, 1, 5*time.Second))
			framework.NewRequestExpect(f).Port(remotePort1).Ensure()

			proxyConfig["tcp"].(map[string]any)["remotePort"] = remotePort2
			proxyBody, _ = json.Marshal(proxyConfig)

			starts := clientProcesses[0].CountOutput(proxyStarted)
			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies/test-tcp").HTTPParams("PUT", "", "/api/store/proxies/test-tcp", map[string]string{
					"Content-Type": "application/json",
				}).Body(proxyBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			framework.ExpectNoError(clientProcesses[0].WaitForOutput(proxyStarted, starts+1, 5*time.Second))
			framework.ExpectNoError(framework.WaitForTCPUnreachable(fmt.Sprintf("127.0.0.1:%d", remotePort1), 100*time.Millisecond, 5*time.Second))
			framework.NewRequestExpect(f).Port(remotePort2).Ensure()
			framework.NewRequestExpect(f).Port(remotePort1).ExpectError(true).Ensure()
		})

		ginkgo.It("delete proxy via API", func() {
			adminPort := f.AllocPort()
			remotePort := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[store]
			path = "%s/store.json"
			`, adminPort, f.TempDirectory)

			_, clientProcesses := f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			proxyConfig := map[string]any{
				"name": "test-tcp",
				"type": "tcp",
				"tcp": map[string]any{
					"localIP":    "127.0.0.1",
					"localPort":  f.PortByName(framework.TCPEchoServerPort),
					"remotePort": remotePort,
				},
			}
			proxyBody, _ := json.Marshal(proxyConfig)

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies").HTTPParams("POST", "", "/api/store/proxies", map[string]string{
					"Content-Type": "application/json",
				}).Body(proxyBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			framework.ExpectNoError(clientProcesses[0].WaitForOutput(proxyStarted, 1, 5*time.Second))
			framework.NewRequestExpect(f).Port(remotePort).Ensure()

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies/test-tcp").HTTPParams("DELETE", "", "/api/store/proxies/test-tcp", nil)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			framework.ExpectNoError(framework.WaitForTCPUnreachable(fmt.Sprintf("127.0.0.1:%d", remotePort), 100*time.Millisecond, 5*time.Second))
			framework.NewRequestExpect(f).Port(remotePort).ExpectError(true).Ensure()
		})

		ginkgo.It("list and get proxy via API", func() {
			adminPort := f.AllocPort()
			remotePort := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[store]
			path = "%s/store.json"
			`, adminPort, f.TempDirectory)

			f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			proxyConfig := map[string]any{
				"name": "test-tcp",
				"type": "tcp",
				"tcp": map[string]any{
					"localIP":    "127.0.0.1",
					"localPort":  f.PortByName(framework.TCPEchoServerPort),
					"remotePort": remotePort,
				},
			}
			proxyBody, _ := json.Marshal(proxyConfig)

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies").HTTPParams("POST", "", "/api/store/proxies", map[string]string{
					"Content-Type": "application/json",
				}).Body(proxyBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies")
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200 && strings.Contains(string(resp.Content), "test-tcp")
			})

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies/test-tcp")
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200 && strings.Contains(string(resp.Content), "test-tcp")
			})

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies/nonexistent")
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 404
			})
		})

		ginkgo.It("store disabled returns 404", func() {
			adminPort := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d
			`, adminPort)

			f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies")
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 404
			})
		})

		ginkgo.It("rejects mismatched type block", func() {
			adminPort := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[store]
			path = "%s/store.json"
			`, adminPort, f.TempDirectory)

			f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			invalidBody, _ := json.Marshal(map[string]any{
				"name": "bad-proxy",
				"type": "tcp",
				"udp": map[string]any{
					"localPort": 1234,
				},
			})

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies").HTTPParams("POST", "", "/api/store/proxies", map[string]string{
					"Content-Type": "application/json",
				}).Body(invalidBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 400
			})
		})

		ginkgo.It("rejects path/body name mismatch on update", func() {
			adminPort := f.AllocPort()
			remotePort := f.AllocPort()

			serverConf := consts.DefaultServerConfig
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d

			[store]
			path = "%s/store.json"
			`, adminPort, f.TempDirectory)

			f.RunProcesses(serverConf, []string{clientConf})
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))

			createBody, _ := json.Marshal(map[string]any{
				"name": "proxy-a",
				"type": "tcp",
				"tcp": map[string]any{
					"localIP":    "127.0.0.1",
					"localPort":  f.PortByName(framework.TCPEchoServerPort),
					"remotePort": remotePort,
				},
			})

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies").HTTPParams("POST", "", "/api/store/proxies", map[string]string{
					"Content-Type": "application/json",
				}).Body(createBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 200
			})

			updateBody, _ := json.Marshal(map[string]any{
				"name": "proxy-b",
				"type": "tcp",
				"tcp": map[string]any{
					"localIP":    "127.0.0.1",
					"localPort":  f.PortByName(framework.TCPEchoServerPort),
					"remotePort": remotePort,
				},
			})

			framework.NewRequestExpect(f).RequestModify(func(r *request.Request) {
				r.HTTP().Port(adminPort).HTTPPath("/api/store/proxies/proxy-a").HTTPParams("PUT", "", "/api/store/proxies/proxy-a", map[string]string{
					"Content-Type": "application/json",
				}).Body(updateBody)
			}).Ensure(func(resp *request.Response) bool {
				return resp.Code == 400
			})
		})
	})

	ginkgo.Describe("Store Visitor API", func() {
		const (
			visitorName    = "test-stcp-visitor"
			visitorStarted = "[" + visitorName + "] start visitor success"
			visitorsPath   = "/api/store/visitors"
			visitorPath    = visitorsPath + "/" + visitorName
		)
		var adminPort int

		ginkgo.BeforeEach(func() {
			adminPort = f.AllocPort()
		})

		visitorBody := func(name string, port int) []byte {
			body, err := json.Marshal(map[string]any{
				"name": name,
				"type": "stcp",
				"stcp": map[string]any{
					"secretKey":  "test-secret",
					"serverName": "test-stcp",
					"bindAddr":   "127.0.0.1",
					"bindPort":   port,
				},
			})
			framework.ExpectNoError(err)
			return body
		}
		visitorRequest := func(method, path string, body []byte, code int) []byte {
			ginkgo.GinkgoHelper()
			r := framework.NewRequest().HTTP().Port(adminPort).HTTPParams(method, "", path, nil).Body(body)
			if body != nil {
				r.HTTPHeaders(map[string]string{"Content-Type": "application/json"})
			}
			resp, err := r.Do()
			framework.ExpectNoError(err)
			framework.ExpectEqual(resp.Code, code, "%s %s: %s", method, path, resp.Content)
			return resp.Content
		}
		expectVisitor := func(v model.VisitorDefinition, port int) {
			ginkgo.GinkgoHelper()
			framework.ExpectEqual(v.Name, visitorName)
			framework.ExpectEqual(v.Type, "stcp")
			framework.ExpectTrue(v.STCP != nil, "missing stcp definition")
			framework.ExpectEqual(v.STCP.BindPort, port)
		}
		expectDefinition := func(body []byte, port int) {
			ginkgo.GinkgoHelper()
			var v model.VisitorDefinition
			framework.ExpectNoError(json.Unmarshal(body, &v))
			expectVisitor(v, port)
		}
		expectStoredVisitor := func(port int) {
			ginkgo.GinkgoHelper()
			var list model.VisitorListResp
			body := visitorRequest(http.MethodGet, visitorsPath, nil, http.StatusOK)
			framework.ExpectNoError(json.Unmarshal(body, &list))
			framework.ExpectEqual(len(list.Visitors), 1)
			expectVisitor(list.Visitors[0], port)
			expectDefinition(visitorRequest(http.MethodGet, visitorPath, nil, http.StatusOK), port)
		}
		waitForAdmin := func() {
			framework.ExpectNoError(framework.WaitForTCPReady(fmt.Sprintf("127.0.0.1:%d", adminPort), 5*time.Second))
		}
		waitForUnreachable := func(port int) {
			framework.ExpectNoError(framework.WaitForTCPUnreachable(fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond, 5*time.Second))
		}

		ginkgo.It("returns 404 when the store is disabled", func() {
			clientConf := consts.DefaultClientConfig + fmt.Sprintf(`
			webServer.addr = "127.0.0.1"
			webServer.port = %d
			`, adminPort)
			f.RunProcesses(consts.DefaultServerConfig, []string{clientConf})
			waitForAdmin()
			visitorRequest(http.MethodGet, visitorsPath, nil, http.StatusNotFound)
		})

		ginkgo.Context("with the store enabled", func() {
			var (
				visitorProc     *process.Process
				visitorConfPath string
				bindPort1       int
			)

			ginkgo.BeforeEach(func() {
				stcpConf := consts.DefaultClientConfig + fmt.Sprintf(`
				[[proxies]]
				name = "test-stcp"
				type = "stcp"
				secretKey = "test-secret"
				localPort = %d
				`, f.PortByName(framework.TCPEchoServerPort))
				_, clients := f.RunProcesses(consts.DefaultServerConfig, []string{stcpConf})
				framework.ExpectNoError(clients[0].WaitForOutput("[test-stcp] start proxy success", 1, 5*time.Second))

				visitorConfPath = f.GenerateConfigFile(fmt.Sprintf(`
				serverAddr = "127.0.0.1"
				serverPort = %d
				webServer.addr = "127.0.0.1"
				webServer.port = %d

				[store]
				path = %q
				`, f.PortByName(consts.PortServerName), adminPort, filepath.Join(f.TempDirectory, "visitor-store.json")))
				var err error
				visitorProc, _, err = f.StartFrpc("-c", visitorConfPath)
				framework.ExpectNoError(err)
				waitForAdmin()

				bindPort1 = f.AllocPort()
				body := visitorRequest(http.MethodPost, visitorsPath, visitorBody(visitorName, bindPort1), http.StatusOK)
				expectDefinition(body, bindPort1)
				framework.ExpectNoError(visitorProc.WaitForOutput(visitorStarted, 1, 5*time.Second))
				framework.NewRequestExpect(f).Port(bindPort1).Ensure()
			})

			ginkgo.It("lists, reads, rebinds and deletes an STCP visitor", func() {
				expectStoredVisitor(bindPort1)

				bindPort2 := f.AllocPort()
				starts := visitorProc.CountOutput(visitorStarted)
				body := visitorRequest(http.MethodPut, visitorPath, visitorBody(visitorName, bindPort2), http.StatusOK)
				expectDefinition(body, bindPort2)
				framework.ExpectNoError(visitorProc.WaitForOutput(visitorStarted, starts+1, 5*time.Second))
				waitForUnreachable(bindPort1)
				framework.NewRequestExpect(f).Port(bindPort2).Ensure()
				framework.NewRequestExpect(f).Port(bindPort1).ExpectError(true).Ensure()
				expectStoredVisitor(bindPort2)

				body = visitorRequest(http.MethodDelete, visitorPath, nil, http.StatusOK)
				framework.ExpectEqual(len(body), 0)
				waitForUnreachable(bindPort2)
				framework.NewRequestExpect(f).Port(bindPort2).ExpectError(true).Ensure()
				visitorRequest(http.MethodGet, visitorPath, nil, http.StatusNotFound)
			})

			ginkgo.It("restores the stored visitor and its listener after restarting frpc", func() {
				_ = visitorProc.Stop()
				waitForUnreachable(bindPort1)

				restarted, _, err := f.StartFrpc("-c", visitorConfPath)
				framework.ExpectNoError(err)
				framework.ExpectNoError(restarted.WaitForOutput(visitorStarted, 1, 5*time.Second))
				waitForAdmin()
				expectStoredVisitor(bindPort1)
				framework.NewRequestExpect(f).Port(bindPort1).Ensure()
			})

			ginkgo.It("rejects an unknown visitor and a mismatched update name", func() {
				visitorRequest(http.MethodGet, visitorsPath+"/nonexistent", nil, http.StatusNotFound)
				visitorRequest(http.MethodPut, visitorPath, visitorBody("other-visitor", f.AllocPort()), http.StatusBadRequest)
				expectStoredVisitor(bindPort1)
			})
		})
	})
})

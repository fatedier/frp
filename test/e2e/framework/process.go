package framework

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/fatedier/frp/pkg/config"
	"github.com/fatedier/frp/test/e2e/framework/consts"
	"github.com/fatedier/frp/test/e2e/pkg/process"
)

type RunProcessesOption func(*runProcessesOptions)

type runProcessesOptions struct {
	readyProxies map[int][]string
	expectExit   map[int]bool
}

func newRunProcessesOptions(opts ...RunProcessesOption) runProcessesOptions {
	o := runProcessesOptions{
		readyProxies: make(map[int][]string),
		expectExit:   make(map[int]bool),
	}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// WithReadyProxies waits only for the named proxies on the specified client.
func WithReadyProxies(clientIndex int, proxyNames ...string) RunProcessesOption {
	return func(o *runProcessesOptions) {
		o.readyProxies[clientIndex] = proxyNames
	}
}

// WithExpectClientExit waits for a client to exit after a failed login.
func WithExpectClientExit(clientIndex int) RunProcessesOption {
	return func(o *runProcessesOptions) {
		o.expectExit[clientIndex] = true
	}
}

// RunProcesses starts one frps and zero or more frpc processes from templates.
func (f *Framework) RunProcesses(
	serverTemplate string,
	clientTemplates []string,
	opts ...RunProcessesOption,
) (*process.Process, []*process.Process) {
	return f.RunProcessesWithBinaries(TestContext.FRPServerPath, TestContext.FRPClientPath, serverTemplate, clientTemplates, opts...)
}

// RunProcessesWithBinaries starts one frps and zero or more frpc processes with explicit binary paths.
func (f *Framework) RunProcessesWithBinaries(
	serverBinaryPath string,
	clientBinaryPath string,
	serverTemplate string,
	clientTemplates []string,
	opts ...RunProcessesOption,
) (*process.Process, []*process.Process) {
	templates := append([]string{serverTemplate}, clientTemplates...)
	outs, ports := f.renderProcessTemplates(templates)

	// Start frps.
	serverPath := f.writeConfigFile("server", outs[0])
	f.serverConfPaths = append(f.serverConfPaths, serverPath)
	serverProcess, err := f.startProcess(processDiagnostic{
		role: "frps", binaryPath: serverBinaryPath, configPath: serverPath, renderedConfig: outs[0],
	})
	ExpectNoError(err)

	if port, ok := ports[consts.PortServerName]; ok {
		ExpectNoError(WaitForTCPReady(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second))
	} else {
		time.Sleep(2 * time.Second)
	}

	return serverProcess, f.startClients(clientBinaryPath, outs[1:], opts...)
}

// RunClients starts additional frpc processes without starting another frps.
// Client indices in opts are relative to this call.
func (f *Framework) RunClients(clientTemplates []string, opts ...RunProcessesOption) []*process.Process {
	return f.RunClientsWithBinaries(TestContext.FRPClientPath, clientTemplates, opts...)
}

// RunClientsWithBinaries starts additional frpc processes with an explicit binary path.
func (f *Framework) RunClientsWithBinaries(
	clientBinaryPath string,
	clientTemplates []string,
	opts ...RunProcessesOption,
) []*process.Process {
	outs, _ := f.renderProcessTemplates(clientTemplates)
	return f.startClients(clientBinaryPath, outs, opts...)
}

func (f *Framework) renderProcessTemplates(templates []string) ([]string, map[string]int) {
	outs, ports, err := f.RenderTemplates(templates)
	ExpectNoError(err)
	for name, port := range ports {
		// RenderTemplates prefers an existing binding over a new allocation.
		if existing, ok := f.usedPorts[name]; ok {
			f.portAllocator.Release(port)
			ports[name] = existing
		} else {
			f.usedPorts[name] = port
		}
	}
	return outs, ports
}

func (f *Framework) startClients(clientBinaryPath string, configs []string, opts ...RunProcessesOption) []*process.Process {
	options := newRunProcessesOptions(opts...)
	firstClient := len(f.clientConfPaths)
	clientProcesses := make([]*process.Process, 0, len(configs))
	for _, clientConf := range configs {
		path := f.writeConfigFile("client", clientConf)
		f.clientConfPaths = append(f.clientConfPaths, path)
		p, err := f.startProcess(processDiagnostic{
			role: "frpc", binaryPath: clientBinaryPath, configPath: path, renderedConfig: clientConf,
		})
		clientProcesses = append(clientProcesses, p)
		ExpectNoError(err)
	}

	allConfirmed := true
	start := time.Now()
	for i, p := range clientProcesses {
		ready := waitForClientReady(f.clientConfPaths[firstClient+i], p, i, options, 5*time.Second)
		if options.expectExit[i] {
			ExpectTrue(ready, "client %d did not exit after login failure", i)
		} else if !ready {
			allConfirmed = false
		}
	}
	if !allConfirmed {
		time.Sleep(1500*time.Millisecond - time.Since(start))
	}

	return clientProcesses
}

// Keep each launch with its own inputs, including failed starts and CLI calls
// that have no corresponding entry in the template config path slices.
func (f *Framework) startProcess(d processDiagnostic) (*process.Process, error) {
	if d.configPath != "" {
		d.args = []string{"-c", d.configPath}
	} else {
		d.args = slices.Clone(d.args)
		d.configPath = configPathFromArgs(d.args)
		d.renderedConfig = f.configSnapshot(d.configPath)
	}

	d.proc = process.NewWithEnvs(d.binaryPath, d.args, f.osEnvs)
	if d.role == "frps" {
		d.index = len(f.serverProcesses)
		f.serverProcesses = append(f.serverProcesses, d.proc)
	} else {
		d.index = len(f.clientProcesses)
		f.clientProcesses = append(f.clientProcesses, d.proc)
	}
	d.startErr = d.proc.Start()
	f.processDiagnostics = append(f.processDiagnostics, d)
	return d.proc, d.startErr
}

func (f *Framework) RunFrps(args ...string) (*process.Process, string, error) {
	p, output, err := f.StartFrps(args...)
	if err != nil {
		return p, output, err
	}
	select {
	case <-p.Done():
	case <-time.After(2 * time.Second):
	}
	return p, p.Output(), nil
}

// StartFrps starts frps without an implicit sleep so tests can wait on an
// explicit readiness event.
func (f *Framework) StartFrps(args ...string) (*process.Process, string, error) {
	p, err := f.startProcess(processDiagnostic{role: "frps", binaryPath: TestContext.FRPServerPath, args: args})
	return p, p.Output(), err
}

// StartFrpsAndWait starts frps and waits for its TCP control listener.
func (f *Framework) StartFrpsAndWait(port int, args ...string) *process.Process {
	p, _, err := f.StartFrps(args...)
	ExpectNoErrorWithOffset(1, err)
	ExpectNoErrorWithOffset(1, WaitForTCPReady(tcpReadyAddr("127.0.0.1", port), 5*time.Second))
	return p
}

func (f *Framework) RunFrpc(args ...string) (*process.Process, string, error) {
	p, output, err := f.StartFrpc(args...)
	if err != nil {
		return p, output, err
	}
	select {
	case <-p.Done():
	case <-time.After(1500 * time.Millisecond):
	}
	return p, p.Output(), nil
}

// StartFrpc starts frpc without an implicit sleep so tests can wait on an
// explicit login or proxy-readiness event.
func (f *Framework) StartFrpc(args ...string) (*process.Process, string, error) {
	p, err := f.startProcess(processDiagnostic{role: "frpc", binaryPath: TestContext.FRPClientPath, args: args})
	return p, p.Output(), err
}

// StartFrpcAndWait starts frpc and waits for the named proxy to start.
func (f *Framework) StartFrpcAndWait(proxyName string, args ...string) *process.Process {
	p, _, err := f.StartFrpc(args...)
	ExpectNoErrorWithOffset(1, err)
	ExpectNoErrorWithOffset(1, waitForProxyStart(p, proxyName, 5*time.Second))
	return p
}

func (f *Framework) GenerateConfigFile(content string) string {
	return f.writeConfigFile("config", content)
}

func (f *Framework) writeConfigFile(kind, content string) string {
	f.configFileIndex++
	return f.WriteTempFile(fmt.Sprintf("frp-e2e-%s-%d", kind, f.configFileIndex), content)
}

type clientProcess interface {
	Done() <-chan struct{}
	WaitForOutput(pattern string, count int, timeout time.Duration) error
	WaitForOutputMatch(description string, timeout time.Duration, matches func(string) bool) error
}

func waitForProxyStart(p clientProcess, name string, timeout time.Duration) error {
	// Older clients include the user in [user.proxy]. Match the whole bracketed name.
	started := regexp.MustCompile(`\[(?:[^\[\]\s]+\.)?` + regexp.QuoteMeta(name) + `\] start proxy success`)
	return p.WaitForOutputMatch("["+name+"] start proxy success", timeout, started.MatchString)
}

// All readiness checks for a client share one deadline.
func waitForClientReady(configPath string, p clientProcess, clientIndex int, opts runProcessesOptions, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	if opts.expectExit[clientIndex] {
		select {
		case <-p.Done():
			return true
		case <-time.After(time.Until(deadline)):
			return false
		}
	}

	waitForOutput := func(pattern string, count int) bool {
		remaining := time.Until(deadline)
		return remaining > 0 && p.WaitForOutput(pattern, count, remaining) == nil
	}
	waitForProxy := func(name string) bool {
		remaining := time.Until(deadline)
		return remaining > 0 && waitForProxyStart(p, name, remaining) == nil
	}
	if names := opts.readyProxies[clientIndex]; len(names) > 0 {
		for _, name := range names {
			if !waitForProxy(name) {
				return false
			}
		}
		return true
	}

	commonCfg, proxyCfgs, visitorCfgs, _, err := config.LoadClientConfig(configPath, false)
	if err != nil {
		return false
	}
	for _, cfg := range proxyCfgs {
		if !waitForProxy(cfg.GetBaseConfig().Name) {
			return false
		}
	}
	switch {
	case len(proxyCfgs) == 0 && len(visitorCfgs) == 0:
		if !waitForOutput("login to server success", 1) {
			return false
		}
	case len(visitorCfgs) > 0:
		// Older clients omit visitor names from startup logs.
		if !waitForOutput("start visitor success", len(visitorCfgs)) {
			return false
		}
	}

	if commonCfg == nil {
		return true
	}
	waitForPort := func(host string, port int) bool {
		return port <= 0 || WaitForTCPReady(tcpReadyAddr(host, port), time.Until(deadline)) == nil
	}
	return waitForPort(commonCfg.WebServer.Addr, commonCfg.WebServer.Port) &&
		waitForPort(commonCfg.MetricsServer.Addr, commonCfg.MetricsServer.Port)
}

func tcpReadyAddr(host string, port int) string {
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// WaitForTCPUnreachable polls a TCP address until a connection fails or timeout.
func WaitForTCPUnreachable(addr string, interval, timeout time.Duration) error {
	if interval <= 0 {
		return fmt.Errorf("invalid interval for TCP unreachable on %s: interval must be positive", addr)
	}
	if timeout <= 0 {
		return fmt.Errorf("invalid timeout for TCP unreachable on %s: timeout must be positive", addr)
	}
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timeout waiting for TCP unreachable on %s", addr)
		}
		dialTimeout := min(interval, remaining)
		conn, err := net.DialTimeout("tcp", addr, dialTimeout)
		if err != nil {
			return nil
		}
		conn.Close()
		time.Sleep(min(interval, time.Until(deadline)))
	}
}

// WaitForTCPReady polls a TCP address until a connection succeeds or timeout.
func WaitForTCPReady(addr string, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("invalid timeout for TCP readiness on %s: timeout must be positive", addr)
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr == nil {
		return fmt.Errorf("timeout waiting for TCP readiness on %s before any dial attempt", addr)
	}
	return fmt.Errorf("timeout waiting for TCP readiness on %s: %w", addr, lastErr)
}

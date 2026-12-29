package scenarios

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/fatedier/frp/test/bench/runner"
)

const httpBody = "frp benchmark\n"

func httpBackend(ctx context.Context) (*backend, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	server := &http.Server{
		ReadHeaderTimeout: 3 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != runner.DefaultHTTPDomain || r.Method != http.MethodGet || r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, httpBody)
		}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(l)
	}()
	return &backend{
		port: l.Addr().(*net.TCPAddr).Port,
		close: func() {
			_ = server.Close()
			<-done
		},
	}, nil
}

func httpRoundTrip(ctx context.Context, tr *http.Transport, target string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+"/", nil)
	if err != nil {
		return err
	}
	req.Host = runner.DefaultHTTPDomain
	req.Close = tr.DisableKeepAlives
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP response %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(httpBody)+1)))
	if err != nil {
		return err
	}
	if string(body) != httpBody {
		return fmt.Errorf("invalid HTTP response body")
	}
	return nil
}

func httpQPS(ctx context.Context, b runner.Binaries, d time.Duration) ([]runner.Sample, error) {
	backend, err := httpBackend(ctx)
	if err != nil {
		return nil, err
	}
	defer backend.close()
	t := runner.Transport{Mux: true, Pool: 1, ProxyType: "http"}
	samples := make([]runner.Sample, 0, 2)
	for _, name := range []string{"keepalive", "short"} {
		s := sample(name, t, d)
		s.Params["workers"], s.Params["warmup"] = workers, warmup.String()
		s.Params["host"], s.Params["response_bytes"] = runner.DefaultHTTPDomain, len(httpBody)
		s.Params["keepalive"] = name == "keepalive"
		err := b.WithPair(ctx, t, backend.port, func(ctx context.Context, p *runner.Pair) error {
			tr := &http.Transport{MaxIdleConnsPerHost: workers, DisableKeepAlives: name == "short"}
			defer tr.CloseIdleConnections()
			return measureRequests(ctx, p, d, &s, "req/s", func() error {
				return httpRoundTrip(ctx, tr, p.Target)
			})
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		samples = append(samples, s)
	}
	return samples, nil
}

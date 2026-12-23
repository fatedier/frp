# AGENTS.md

## Development Commands

### Build
- `make build` - Build both frps and frpc binaries
- `make frps` - Build server binary only
- `make frpc` - Build client binary only
- `make all` - Build everything with formatting

### Testing
- `make test` - Run unit tests
- `make bench` - Run microbenchmarks (6 x 100ms) and save results in `.cache/bench/`. Override with `BENCH_PKGS`, `BENCH_PATTERN`, `BENCH_COUNT`, `BENCH_TIME`, `BENCH_CPU`, or `BENCH_OUT`.
- `make bench-compare OLD=old.bench NEW=new.bench` - Compare results with benchstat. Pass extra flags through `BENCHSTAT_ARGS`.
- `make bench-e2e-quick` - Run local TCP throughput and slow-stream memory benchmarks. Override with `BENCH_SCENARIOS`, `BENCH_COUNT`, `BENCH_DURATION`, or `BENCH_OUT`.
- `make bench-e2e` - Run all seven scenarios in Docker with the same overrides. Both modes accept `FRPS_PATH` and `FRPC_PATH` for target binaries with `metricsServer` support.
- `make e2e` - Run end-to-end tests
- `make e2e-trace` - Run e2e tests with trace logging
- `make alltest` - Run all tests including vet, unit tests, and e2e

### Code Quality
- `make fmt` - Run go fmt
- `make fmt-more` - Run gofumpt for more strict formatting
- `make gci` - Run gci import organizer
- `make vet` - Run go vet
- `golangci-lint run` - Run comprehensive linting (configured in .golangci.yml)

### Assets
- `make web` - Build web dashboards (frps and frpc)

### Cleanup
- `make clean` - Remove built binaries and temporary files

## Testing

- E2E tests using Ginkgo/Gomega framework
- Mock servers in `/test/e2e/mock/`
- Run: `make e2e` or `make alltest`

## Agent Runbooks

Operational procedures for agents are in `doc/agents/`:
- [Benchmarking](doc/agents/benchmark.md) - L1 microbenchmarks, L2 scenarios, and version comparisons
- `doc/agents/release.md` - Release process

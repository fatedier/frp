#!/bin/sh

set -eu

ROOT=$(unset CDPATH && cd "$(dirname "$0")/.." && pwd)

usage() {
    echo "Usage: $0 [--compare OLD NEW [benchstat args...]]" >&2
    exit 2
}

if [ "${1:-}" = "--compare" ]; then
    [ "$#" -ge 3 ] && [ -n "$2" ] && [ -n "$3" ] || usage
    old=$2
    new=$3
    shift 3
    for file in "$old" "$new"; do
        if [ ! -f "$file" ]; then
            echo "Benchmark file not found: $file" >&2
            exit 1
        fi
    done
    if ! command -v benchstat >/dev/null 2>&1; then
        echo "benchstat not found. Run: go install golang.org/x/perf/cmd/benchstat@latest" >&2
        exit 1
    fi

    # Newer benchstat splits tables on every differing file header by default.
    if benchstat -h 2>&1 | grep -q '^[[:space:]]*-ignore '; then
        set -- -ignore frp-commit,frp-branch,go-version,frp-version,bench-mode,gomaxprocs "$@"
    fi
    exec benchstat "$@" "$old" "$new"
fi
[ "$#" -eq 0 ] || usage

cd "$ROOT"
if [ "${NOWEB_TAG+x}" != x ]; then
    NOWEB_TAG=
    if [ ! -d web/frps/dist ] || [ ! -d web/frpc/dist ]; then
        NOWEB_TAG=noweb
    fi
fi

set -- -run='^$' -bench="${BENCH_PATTERN:-.}" -benchmem -count="${BENCH_COUNT:-6}" -benchtime="${BENCH_TIME:-100ms}"
if [ -n "${BENCH_CPU:-}" ]; then
    set -- "$@" -cpu="$BENCH_CPU"
fi
if [ -n "${NOWEB_TAG#,}" ]; then
    set -- "$@" -tags="${NOWEB_TAG#,}"
fi

# Split package patterns on whitespace without expanding shell globs.
pkgs=${BENCH_PKGS:-'./assets/... ./cmd/... ./client/... ./server/... ./pkg/...'}
set -f
for pkg in $pkgs; do
    set -- "$@" "$pkg"
done

commit=$(git rev-parse HEAD)
branch=$(git rev-parse --abbrev-ref HEAD)
goVersion=$(go env GOVERSION)
out=${BENCH_OUT:-"$ROOT/.cache/bench/$(date +%Y%m%d-%H%M%S)-$(git rev-parse --short HEAD).bench"}
mkdir -p "$(dirname "$out")"
echo "Benchmark results: $out" >&2

# POSIX sh reports only tee's status for a pipeline. Save go test's status separately.
statusFile=$(mktemp "${TMPDIR:-/tmp}/frp-bench.XXXXXX")
trap 'rm -f "$statusFile"' EXIT
{
    printf 'frp-commit: %s\nfrp-branch: %s\ngo-version: %s\n\n' "$commit" "$branch" "$goVersion"
    status=0
    go test "$@" || status=$?
    printf '%s\n' "$status" > "$statusFile"
} 2>&1 | tee "$out"
read -r status < "$statusFile"
exit "$status"

#!/bin/sh

set -eu

fail() {
    echo "$*" >&2
    exit 1
}

[ "$#" -le 1 ] || fail "Usage: $0 [--mode=quick|local|docker]"
case ${1:---mode=docker} in
    --mode=quick|--mode=local)
        mode=${1#--mode=}
        scenarios=${BENCH_SCENARIOS:-tcp-throughput,slow-stream-mem}
        case ",$(printf '%s' "$scenarios" | tr -d '[:space:]')," in
            *,rtt-ramp,*|*,short-conn-cps,*|*,weak-net,*|*,http-qps,*|*,udp-pps,*)
                fail "rtt-ramp, short-conn-cps, weak-net, http-qps and udp-pps require --mode=docker" ;;
        esac
        ;;
    --mode=docker)
        mode=docker
        scenarios=${BENCH_SCENARIOS:-tcp-throughput,rtt-ramp,slow-stream-mem,short-conn-cps,weak-net,http-qps,udp-pps}
        ;;
    *) fail "Usage: $0 [--mode=quick|local|docker]" ;;
esac

ROOT=$(unset CDPATH && cd "$(dirname "$0")/.." && pwd)
caller=$PWD
cd "$ROOT"
if [ -n "${FRPS_PATH:-}" ] || [ -n "${FRPC_PATH:-}" ]; then
    commit=external
    branch=external
    short=external
else
    commit=$(git rev-parse HEAD)
    branch=$(git rev-parse --abbrev-ref HEAD)
    short=$(git rev-parse --short HEAD)
fi
out=${BENCH_OUT:-"$ROOT/.cache/bench/$(date +%Y%m%d-%H%M%S)-$short-l2-$mode.bench"}
case "$out" in
    /*) ;;
    *) out="$caller/$out" ;;
esac
mkdir -p "$(dirname "$out")"
outdir=$(unset CDPATH && cd "$(dirname "$out")" && pwd)
name=$(basename "$out")

if [ "${NOWEB_TAG+x}" != x ]; then
    NOWEB_TAG=
    if [ ! -d web/frps/dist ] || [ ! -d web/frpc/dist ]; then
        NOWEB_TAG=noweb
    fi
fi

if [ "$mode" = docker ]; then
    goos=linux
    arch=$(docker info --format '{{.Architecture}}')
    case "$arch" in
        aarch64|arm64) goarch=arm64 ;;
        x86_64|amd64) goarch=amd64 ;;
        *) fail "Unsupported Docker architecture: $arch" ;;
    esac
    image=frp-bench-e2e:local
    # Docker's layer cache keeps an unchanged Dockerfile inexpensive.
    docker build --platform "linux/$goarch" -t "$image" test/bench/docker
    actual=$(docker image inspect --format '{{.Architecture}}' "$image")
    [ "$actual" = "$goarch" ] || fail "Expected $goarch image, got $actual"
else
    goos=$(go env GOHOSTOS)
    goarch=$(go env GOHOSTARCH)
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/frp-bench-e2e.XXXXXX")
child=
trap '
    status=$?
    if [ -n "$child" ]; then
        kill -TERM "$child" 2>/dev/null || :
        wait "$child" 2>/dev/null || :
    fi
    if [ "$status" -ne 0 ] && [ -s "$tmp/cid" ]; then
        docker rm -f "$(cat "$tmp/cid")" >/dev/null 2>&1 || :
    fi
    rm -rf "$tmp"
' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$tmp/bin"

build() {
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags "-s -w" -o "$tmp/bin/$1" -tags "$2" "$3"
}

prepare_binary() {
    if [ -n "$2" ]; then
        case "$2" in
            /*) path=$2 ;;
            *) path=$caller/$2 ;;
        esac
        [ -f "$path" ] && [ -x "$path" ] || fail "Missing or non-executable $1: $path"
        cp "$path" "$tmp/bin/$1"
    else
        tags=$1
        if [ -n "${NOWEB_TAG#,}" ]; then
            tags="$tags,${NOWEB_TAG#,}"
        fi
        build "$1" "$tags" "./cmd/$1"
    fi
}

prepare_binary frps "${FRPS_PATH:-}"
prepare_binary frpc "${FRPC_PATH:-}"
build bench-e2e "" ./test/bench

# Query both versions with -v in the target OS, including for external binaries.
set -- --mode="$mode" --scenarios="$scenarios" --count="${BENCH_COUNT:-5}" --commit="$commit" --branch="$branch"
if [ -n "${BENCH_DURATION:-}" ]; then
    set -- "$@" --duration="$BENCH_DURATION"
fi
echo "Benchmark results: $outdir/$name and $outdir/${name%.bench}.summary.json" >&2
if [ "$mode" = docker ]; then
    # Default Docker AppArmor profiles on Linux deny mount even with SYS_ADMIN,
    # blocking ip netns add from marking /run/netns shared.
    security_opts=$(docker info --format '{{.SecurityOptions}}' 2>/dev/null || :)
    apparmor_opt=
    case "$security_opts" in
        *apparmor*) apparmor_opt=--security-opt=apparmor=unconfined ;;
    esac
    bench_mount="$tmp/bin:/bench:ro"
    results_mount="$outdir:/results"
    case "$security_opts" in
        *selinux*)
            bench_mount="$bench_mount,z"
            results_mount="$results_mount:z"
            ;;
    esac
    uid_opt=
    gid_opt=
    case "$security_opts" in
        *rootless*) ;;
        *)
            uid_opt="--env=BENCH_UID=$(id -u)"
            gid_opt="--env=BENCH_GID=$(id -g)"
            ;;
    esac
    set -- docker run --rm --init --cpus=4 --memory=4g --ulimit nofile=65536:65536 \
        --cap-add=NET_ADMIN --cap-add=SYS_ADMIN ${apparmor_opt:+"$apparmor_opt"} \
        ${uid_opt:+"$uid_opt"} ${gid_opt:+"$gid_opt"} --cidfile "$tmp/cid" \
        -v "$bench_mount" -v "$results_mount" "$image" \
        /bench/bench-e2e --frps=/bench/frps --frpc=/bench/frpc --out="/results/$name" --gomaxprocs=4 --netns "$@"
else
    set -- "$tmp/bin/bench-e2e" --frps="$tmp/bin/frps" --frpc="$tmp/bin/frpc" --out="$outdir/$name" "$@"
fi

# The driver writes the files itself. Preserve its exit status without a pipeline.
"$@" &
child=$!
status=0
wait "$child" || status=$?
child=
exit "$status"

#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

mode=all
if [[ ${1:-} =~ ^--(upstream|conversion|conversion9|ccapi|registry|generator|go-generator|go-oci|py-oci|jammy|js-layer|otel|oci|oci-index|headers|exec|providers|licenses|android|venv|ruff|lint|logging|runtime|extensions|sqlite|transitions|java|java-resources|starlark|proto|descriptors|pyproto|pyexec|pytool|glop|cpsat|vitest|npm|typescript|compiler-change|fresh-worker|bazel-env|format|tar)$ ]]; then
    mode=${1#--}
    shift
fi
samples=${1:-20}
upstream=${2:-3}
if [[ $mode != all ]]; then upstream=${1:-3}; fi
if [[ ! $samples =~ ^[1-9][0-9]*$ || ! $upstream =~ ^[1-9][0-9]*$ ]]; then
    echo "usage: $0 [fixture runs] [upstream runs] | {--upstream|--conversion|--conversion9|--ccapi|--registry|--generator|--go-generator|--go-oci|--py-oci|--jammy|--js-layer|--otel|--oci|--oci-index|--headers|--exec|--providers|--licenses|--android|--venv|--ruff|--lint|--logging|--runtime|--extensions|--sqlite|--transitions|--java|--java-resources|--starlark|--proto|--descriptors|--pyproto|--pyexec|--pytool|--glop|--cpsat|--vitest|--npm|--typescript|--compiler-change|--fresh-worker|--bazel-env|--format|--tar} [runs]" >&2
    exit 2
fi

if [[ $mode == compiler-change || $mode == fresh-worker || $mode == bazel-env ]]; then
    bench=CompilerChange
    if [[ $mode == fresh-worker ]]; then bench=FreshWorker; fi
    if [[ $mode == bazel-env ]]; then bench=BazelEnv; fi
    exec nix develop -c go test -count=1 -timeout=30m -v -run '^$' \
        -bench "^Benchmark$bench\$" -benchtime="${upstream}x" ./integration
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p benchmarks

run() {
    FAZEL_BENCHMARK_OUTPUT="$tmp/$1.md" nix develop -c go test \
        -count=1 -timeout=30m -run '^$' -bench "^Benchmark$1\$" \
        -benchtime="${2}x" ./integration
}

if [[ $mode != all && $mode != upstream ]]; then
    bench=${mode^}
    if [[ $mode == go-generator ]]; then bench=GoGenerator; fi
    if [[ $mode == go-oci ]]; then bench=GoOCI; fi
    if [[ $mode == py-oci ]]; then bench=PyOCI; fi
    if [[ $mode == js-layer ]]; then bench=JSLayer; fi
    if [[ $mode == java-resources ]]; then bench=JavaResources; fi
    if [[ $mode == otel ]]; then bench=OpenTelemetry; fi
    if [[ $mode == oci ]]; then bench=OCI; fi
    if [[ $mode == oci-index ]]; then bench=OCIIndex; fi
    if [[ $mode == headers ]]; then bench=HeaderFanout; fi
    if [[ $mode == sqlite ]]; then bench=SQLite; fi
    if [[ $mode == cpsat ]]; then bench=CPSAT; fi
    if [[ $mode == pyproto ]]; then bench=PyProto; fi
    if [[ $mode == pyexec ]]; then bench=PyExec; fi
    if [[ $mode == pytool ]]; then bench=PyTool; fi
    if [[ $mode == ccapi ]]; then bench=CCAPI; fi
    if [[ $mode == typescript ]]; then bench=TypeScriptSDK; fi
    run "$bench" "$upstream"
    cp "$tmp/$bench.md" "benchmarks/${mode^^}_BENCHMARKS.md"
    cat "benchmarks/${mode^^}_BENCHMARKS.md"
    exit 0
fi
run Upstream "$upstream"
cp "$tmp/Upstream.md" benchmarks/UPSTREAM_BENCHMARKS.md
cat benchmarks/UPSTREAM_BENCHMARKS.md
if [[ $mode == upstream ]]; then exit 0; fi
run Comparison "$samples"
run Catalog 1
cat "$tmp/Comparison.md" "$tmp/Catalog.md" > benchmarks/BENCHMARKS.md
cat benchmarks/BENCHMARKS.md

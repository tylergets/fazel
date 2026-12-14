#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

mode=all
if [[ ${1:-} == --upstream || ${1:-} == --registry || ${1:-} == --generator || ${1:-} == --headers || ${1:-} == --exec ]]; then
    mode=${1#--}
    shift
fi
samples=${1:-20}
upstream=${2:-3}
if [[ $mode != all ]]; then upstream=${1:-3}; fi
if [[ ! $samples =~ ^[1-9][0-9]*$ || ! $upstream =~ ^[1-9][0-9]*$ ]]; then
    echo "usage: $0 [fixture runs] [upstream runs] | {--upstream|--registry|--generator|--headers|--exec} [runs]" >&2
    exit 2
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

run() {
    FAZEL_BENCHMARK_OUTPUT="$tmp/$1.md" nix develop -c go test \
        -count=1 -timeout=30m -run '^$' -bench "^Benchmark$1\$" \
        -benchtime="${2}x" ./integration
}

if [[ $mode == registry || $mode == generator || $mode == headers || $mode == exec ]]; then
    bench=${mode^}
    if [[ $mode == headers ]]; then bench=HeaderFanout; fi
    run "$bench" "$upstream"
    cp "$tmp/$bench.md" "${mode^^}_BENCHMARKS.md"
    cat "${mode^^}_BENCHMARKS.md"
    exit 0
fi
run Upstream "$upstream"
cp "$tmp/Upstream.md" UPSTREAM_BENCHMARKS.md
cat UPSTREAM_BENCHMARKS.md
if [[ $mode == upstream ]]; then exit 0; fi
run Comparison "$samples"
run Catalog 1
cat "$tmp/Comparison.md" "$tmp/Catalog.md" > BENCHMARKS.md
cat BENCHMARKS.md

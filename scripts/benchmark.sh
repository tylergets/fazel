#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

mode=all
if [[ ${1:-} == --upstream ]]; then
    mode=upstream
    shift
fi
samples=${1:-20}
upstream=${2:-3}
if [[ $mode == upstream ]]; then upstream=${1:-3}; fi
if [[ ! $samples =~ ^[1-9][0-9]*$ || ! $upstream =~ ^[1-9][0-9]*$ ]]; then
    echo "usage: $0 [fixture runs] [upstream runs] | --upstream [upstream runs]" >&2
    exit 2
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

run() {
    FAZEL_BENCHMARK_OUTPUT="$tmp/$1.md" nix develop -c go test \
        -count=1 -timeout=30m -run '^$' -bench "^Benchmark$1\$" \
        -benchtime="${2}x" ./integration
}

run Upstream "$upstream"
cp "$tmp/Upstream.md" UPSTREAM_BENCHMARKS.md
cat UPSTREAM_BENCHMARKS.md
if [[ $mode == upstream ]]; then exit 0; fi
run Comparison "$samples"
run Catalog 1
cat "$tmp/Comparison.md" "$tmp/Catalog.md" > BENCHMARKS.md
cat BENCHMARKS.md

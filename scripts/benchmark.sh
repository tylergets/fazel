#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

samples=${1:-20}
if [[ ! $samples =~ ^[1-9][0-9]*$ ]]; then
    echo "usage: $0 [positive sample count]" >&2
    exit 2
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

run() {
    FAZEL_BENCHMARK_OUTPUT="$tmp/$1.md" nix develop -c go test \
        -count=1 -timeout=30m -run '^$' -bench "^Benchmark$1\$" \
        -benchtime="${2}x" ./integration
}

run Comparison "$samples"
run Catalog 1
cat "$tmp/Comparison.md" "$tmp/Catalog.md" > BENCHMARKS.md
cat BENCHMARKS.md

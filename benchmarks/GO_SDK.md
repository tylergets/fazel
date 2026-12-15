# Go SDK repository setup

`rules_go` reads `VERSION` before writing the SDK repository's BUILD and
version files. Fazel used to publish the extracted SDK and copy its 17,374
entries into a second tree. Since `7198545`, it finishes the verified tree
in place when the rule only inspects it, then publishes it atomically.
Paths used as strings retain their original snapshot.

Nine alternating pairs on 2026-12-15, comparing `7cbb621` with `7198545`.
Medians in milliseconds, including CLI startup for wall time:

| State | Wall before | Wall after | Analysis before | Analysis after |
| --- | ---: | ---: | ---: | ---: |
| Cold | 2,633 | 1,884 | 2,621 | 1,874 |
| Same checkout | 5.358 | 5.703 | 1.769 | 1.876 |
| Forced reanalysis | 124.7 | 123.9 | 118.8 | 117.7 |

Cold wall time fell 28%. Cold peak RSS was 27.48 MiB for both binaries.
The warm difference was under 0.4 ms. Each pair started with separate
empty caches and offline, Nix-pinned archives. A BUILD comment forced
reanalysis while preserving the action hit. All 54 builds matched Bazel
9.3.3's `version.txt`, which includes Go 1.27.4's `wasm_exec.js`.
This isolates repository setup from [compiling Go](GO-GENERATOR_BENCHMARKS.md).

```sh
baseline=$(mktemp -d)
git archive 7cbb621 | tar -x -C "$baseline"
(cd "$baseline" && nix develop -c go build -o "$baseline/fazel" ./cmd/fazel)
FAZEL_BENCHMARK_BASELINE="$baseline/fazel" nix develop -c go test \
  -run '^$' -bench '^BenchmarkGoSDK$' -benchtime=9x -count=1 -v ./integration
```

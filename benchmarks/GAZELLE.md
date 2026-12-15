# Gazelle repository reuse

`BenchmarkGazelleRepository` runs Gazelle 0.51.3's `go_deps` extension,
builds its tools from the vendored sources with Go 1.27.4, and imports
`github.com/google/uuid` v1.6.0 from the Nix-pinned module proxy. The rule
reads `GoInfo` from the generated `go_library` and writes its import path
and ordered source paths to `package.txt`. This isolates repository work
from [compiling a Go program](GO-GENERATOR_BENCHMARKS.md).

Three alternating pairs on 2026-12-15, comparing `cc42f82` with `ce717ca`,
eight jobs, private Go caches. Medians in milliseconds, including CLI
startup for wall time. All 18 builds matched Bazel 9.3.3.

| State | Wall before | Wall after | Analysis before | Analysis after |
| --- | ---: | ---: | ---: | ---: |
| Cold | 22,472 | 23,653 | 22,428 | 23,634 |
| Same checkout | 12.95 | 21.63 | 7.30 | 10.77 |
| BUILD edit | 17,929 | 512 | 17,895 | 487.7 |

Each binary started with an empty cache. A BUILD comment invalidated
analysis while preserving the single action hit. Fazel previously rebuilt
the tools and fetched the module on every such edit. Reusing both imports
reduced peak RSS on reanalysis from 275.2 to 81.6 MiB. Other builds were
running: cold and same-checkout medians were higher, with overlapping
ranges. Only the BUILD edit improved consistently across all three pairs.

With a primed host Go cache, nine additional alternating pairs on the same
UUID import reduced median BUILD-edit wall time from 1,423 to 398 ms
(analysis 1,393 to 379 ms). These used a shared disk cache, distinct BUILD
comments per invocation and one untimed warmup per binary.

## SDK glob and bootstrap tool reuse

Two further comparisons used the same host-cache setup, 15 alternating
pairs each. Each invocation reevaluated the BUILD file, restored one
action and matched Bazel's `package.txt`. Medians in milliseconds:

| Change | Wall before | Wall after | Analysis before | Analysis after |
| --- | ---: | ---: | ---: | ---: |
| Reuse recursive SDK globs (`c6362c6` → `c276e8f`) | 292.7 | 236.8 | 279.8 | 223.9 |
| Verify bootstrap tools in place (`c276e8f` → `e208f9e`) | 326.4 | 255.6 | 306.6 | 246.5 |

The second run overlapped other builds and had much wider timing ranges.
Compare within each row. Median peak RSS in the second comparison fell
from 78.7 to 46.2 MiB. When the published tool still matches the manifest,
analysis no longer loads another copy of its binary into memory. Execution
inputs still travel with the graph for fresh workers.

## Shared Starlark imports

`BenchmarkGoPackages` loads `rules_go` from 128 BUILD packages, then writes
each library's `GoInfo` import path and source path into a single output.
Five alternating pairs (`e208f9e` → `ce9c545`) matched Bazel 9 on all
30 builds. Sharing frozen `.bzl` globals across packages and configurations
reduced median BUILD-edit wall time from 1,565 to 622 ms, analysis from
1,546 to 604 ms and peak RSS from 56.1 to 43.4 MiB.

Other builds were running. Cold wall time fell from 7.23 to 5.97 s, while
same-checkout time rose from 17.4 to 29.7 ms. An analysis hit skips `.bzl`
evaluation entirely. On the single UUID import with a primed host Go cache,
nine alternating pairs measured BUILD-edit wall time of 289 versus 251 ms.

## Gazelle 0.55.0 and the public Go proxy

With default version selection, Gazelle tries to fetch versioned `.mod`
files asynchronously before running `go list -m`. On `33fb359` those
optional requests failed. Go could resolve the modules anyway, but Fazel
had to retry analysis each time. `f5cde9b` accepts public Go proxy metadata,
checks supplied SHA-256 facts and retains the retry on genuine failures.

The probe used `go_deps.from_file` with `github.com/google/uuid` v1.6.0,
Go 1.27.4, `GOPROXY=https://proxy.golang.org`, a primed host Go cache and
separate Fazel caches. Four genrules copied `config.json`, `go_env.bzl`,
`go_tools.bzl` and `WORKSPACE` from `@bazel_gazelle_go_repository_config`.
All 20 builds matched Bazel 9.3.3. After one priming build per binary,
nine alternating pairs with eight jobs gave these medians:

| Revision | Wall | Analysis | Analysis hits | BUILD evaluations per repeat |
| --- | ---: | ---: | ---: | ---: |
| `33fb359` | 320.6 ms | 310.8 ms | 0/9 | 2 |
| `f5cde9b` | 16.2 ms | 12.2 ms | 9/9 | 0 |

The single priming builds took 5.24 and 6.64 s respectively. The new
binary fetched 185 `.mod` files during initial resolution in a separate
progress-enabled run. The second build needed no downloads. `TestGazelleGoProxy`
exercises the upstream download helper offline with a local TLS server,
including a malformed response, retry, cached pin and wrong checksum.

## Reproduction

To reproduce the private-cache comparison:

```sh
baseline=$(mktemp -d)
git archive cc42f82 | tar -x -C "$baseline"
(cd "$baseline" && nix develop -c go build -o "$baseline/fazel" ./cmd/fazel)
FAZEL_BENCHMARK_BASELINE="$baseline/fazel" nix develop -c go test \
  -run '^$' -bench '^BenchmarkGazelleRepository$' -benchtime=3x \
  -timeout=20m -count=1 -v ./integration
```

For the 128-package comparison, use `e208f9e` as the baseline, check out
`ce9c545` for the benchmark and set `-bench '^BenchmarkGoPackages$'`
and `-benchtime=5x`.

# ShellCheck and Ruff lint aspects with Bazel 9

2026-12-15 21:18 UTC. Fazel `06f32ef` and Bazel 9.3.3, median seconds over
three runs per tool and cache state on a shared host. All 30 timed builds
matched on 12 products by relative path, type, SHA-256, executable bits
and symlink destination. Both tools ran the same upstream lint aspects
and SARIF converter.

These timings predate [the tool snapshot optimization](FRESH_WORKER_BENCHMARKS.md#shellcheck-and-ruff).

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| ShellCheck 0.11.0 and Ruff 0.17.6 | 12 | Cold | 3.966332 | 6.597055 | 1.66× |
| ShellCheck 0.11.0 and Ruff 0.17.6 | 12 | Same checkout | 0.009830 | 4.642180 | 472.25× |
| ShellCheck 0.11.0 and Ruff 0.17.6 | 12 | Fresh checkout, disk | 0.009331 | 5.801647 | 621.74× |
| ShellCheck 0.11.0 and Ruff 0.17.6 | 12 | Fresh worker, HTTP | 0.232198 | 8.598960 | 37.03× |
| ShellCheck 0.11.0 and Ruff 0.17.6 | 12 | Source edit | 0.065830 | 4.420256 | 67.15× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| ShellCheck 0.11.0 and Ruff 0.17.6 | Cold | 3762.176 | 20.706 | 70.134 | 1783.281 | 4049.084 |
| ShellCheck 0.11.0 and Ruff 0.17.6 | Same checkout | 4.913 | 0.236 | 0.326 | 1773.051 | 1859.236 |
| ShellCheck 0.11.0 and Ruff 0.17.6 | Fresh checkout, disk | 4.074 | 0.249 | 1.385 | 1428.083 | 2477.931 |
| ShellCheck 0.11.0 and Ruff 0.17.6 | Fresh worker, HTTP | 205.049 | 18.689 | 2.785 | 1814.938 | 5562.520 |
| ShellCheck 0.11.0 and Ruff 0.17.6 | Source edit | 4.236 | 0.273 | 55.813 | 1380.640 | 2059.127 |

## Targets

- ShellCheck 0.11.0 and Ruff 0.17.6: `//:lint`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --lint 3`. The [fixture](../integration/registry_test.go)
  applies the upstream aspect_rules_lint 2.9.1 aspects to a shell library
  and a tagged Python filegroup. Two rules_multitool hubs select the tools.
  The Ruff patcher also resolves diff.bzl's private diffutils toolchain.
- Compare the two tool symlinks and the human diagnostics, machine reports,
  exit codes and SARIF for each language. Bazel creates the links internally
  and caches six processes. Fazel caches all eight actions.
- Fixing F821 in worker.py reruns two Ruff invocations and SARIF conversion.
  The shell source still triggers SC2086.
- Eight jobs, local execution, offline inputs, alternating tool order and
  a pre-extracted Bazel 9.3.3 in batch mode. The same checkout and edit
  reuse the cold build's caches. The fresh checkout shares disk caches;
  the fresh worker starts with empty disk caches and a primed HTTP server.
  Setup, cache seeding and product checks are untimed.

## Editing unrelated extension facts

`BenchmarkLintLockEdits` starts with Bazel 9.3.3's generated `MODULE.bazel.lock`
and changes a different extension's version field on every build. Fazel now
checks the facts visible to the extensions that ran. A watched read of the
whole file still invalidates analysis on any edit.

| Fazel | Wall (ms) | Analysis | Inputs | Execution | BUILD evaluations |
| --- | ---: | ---: | ---: | ---: | ---: |
| `d36515a` | 650.0 | 627.3 | 0.433 | 0.357 | 165 |
| `8b3bf1d` | 9.984 | 5.068 | 0.306 | 0.384 | 0 |

Medians of nine alternating pairs with eight jobs on a shared Ryzen 9 7940HS.
Each binary warmed its own checkout and disk cache. All 18 builds matched
Bazel's 12 products and restored eight actions. The new build finished faster
in every pair. These timings compare Fazel revisions; the source edit in the
five-state comparison above changes a Python file.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/d36515a/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkLintLockEdits$' -benchtime=9x -count=1 -v ./integration
```

## Cold archive extraction

Resolving the lint toolchains unpacks a 51 MB Kotlin release made mostly
of worker JARs. `4e38a8f` uses ISA-L's `igzip` for large gzip archives
whose size hint indicates at most threefold expansion. The Go SDK stays
on the in-process decoder: piping its 257 MB tar stream was slower in a
separate nine-pair trial.

| Fazel | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `84e6748` | 6,108 | 5,972 | 27.2 | 92.0 |
| `4e38a8f` | 5,499 | 5,359 | 24.5 | 102.4 |

Nine alternating pairs on a shared Ryzen 9 7940HS, each with eight jobs,
an empty cache and offline Nix inputs. All 18 builds evaluated 165 BUILD
files, executed eight actions and matched Bazel 9.3.3's 12 products.
The new decoder won six pairs. Concurrent checks caused large swings in
wall time (2.77–11.37 s), so compare within this run only.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/84e6748/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkLintCold$' -benchtime=9x -count=1 -v ./integration
```

## Switching worktrees with different lint rules

`BenchmarkLintWorktrees` alternates fresh checkouts with the same
`MODULE.bazel` and BUILD file. One version of `lint.bzl` passes
`--ignore=F821` to Ruff. The other reports the undefined name, so the
expected diagnostics, exit code and SARIF depend on the checkout.

| Fazel | Wall (ms) | Analysis | Inputs | Execution | BUILD evaluations |
| --- | ---: | ---: | ---: | ---: | ---: |
| `cdec0c3` | 495.4 | 480.3 | 0.319 | 1.439 | 165 |
| `af9eccc` | 12.57 | 5.182 | 0.282 | 1.752 | 0 |

Medians of ten alternating pairs on a shared Ryzen 9 7940HS with eight
jobs. Each binary primed its own disk cache with both configurations.
All 20 timed builds restored eight actions and matched the corresponding
12 Bazel 9.3.3 products. The new build finished faster in all ten pairs.
Concurrent checks affected wall times. Checkout creation, cache priming
and product comparisons were outside the timed interval.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/cdec0c3/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkLintWorktrees$' -benchtime=10x -count=1 -v ./integration
```

## Moving a tool lockfile between branches

`BenchmarkLintWatchSets` adds a second difference to the Ruff example:
one checkout moves `multitool.lock.json` into `tools/` and updates
`tools.MODULE.bazel`. The root `MODULE.bazel` includes the same fragment
in both trees. The `rules_multitool` extension now reads a different file.

| Fazel | Wall (ms) | Analysis | Inputs | Execution | BUILD evaluations |
| --- | ---: | ---: | ---: | ---: | ---: |
| `5e366cb` | 540.3 | 522.9 | 0.431 | 1.665 | 165 |
| `dd21c1e` | 19.06 | 7.016 | 0.334 | 2.048 | 0 |

Medians of ten alternating pairs with the same setup as above. All 20
builds restored eight actions and matched the 12 Bazel 9.3.3 products
for their checkout. Keeping both sets of watched paths avoided reanalysis
on every switch. The host ran other checks during the measurement.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/5e366cb/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkLintWatchSets$' -benchtime=10x -count=1 -v ./integration
```

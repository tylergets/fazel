# Collecting 4,095 licenses with rules_license

`BenchmarkLicenseAnalysis` builds `//:manifest` with upstream
`rules_license` 1.0.0. Its aspect collects licenses and their users across
overlapping filegroup dependencies. The final rule flattens two provider
depsets, sorts the results by label and writes one JSON report.

Fazel previously compared each Starlark provider with every earlier entry.
The index now uses direct scalar fields to find possible duplicates.
It compares the complete provider within each bucket, so nested lists,
tuples and depsets still affect equality.

| Build | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `2749389` | 2254.4 | 2199.4 | 0.056 | 7.125 |
| Indexed providers | 693.1 | 662.4 | 0.057 | 8.045 |

Each column reports a separate median across 11 alternating pairs.
Each process started with a new checkout and empty cache, evaluated
eight BUILD files and executed one action. All 22 reports matched Bazel
9.3.3 byte for byte. Checkout and comparison are outside the wall time.

The indexed build finished faster in all 11 pairs. The median within-pair
wall reduction was 68.6%. Load varied on the shared Ryzen 9 7940HS host:
the baseline ranged from 1.543 to 13.633 s and the candidate from 0.528
to 1.401 s. All samples are included.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/2749389/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkLicenseAnalysis$' -benchtime=11x -count=1 -v ./integration
```

## Reusing a large report

The action cache and the analysis graph both used to carry the complete
JSON. For compressible literal writes of 1–64 MiB, Fazel now keeps a
compressed fallback and the content digest in the graph. A cache hit
skips decompression. If the action entry is missing, Fazel checks the
expanded length and SHA-256 before publishing the reconstructed output.

| Checkout | Build | Wall (ms) | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Same | `9ccdccf` | 13.641 | 6.631 | 0.050 | 3.381 |
| Same | Packed | 5.361 | 1.625 | 0.073 | 0.259 |
| Fresh worker, HTTP | `9ccdccf` | 24.097 | 11.995 | 0.061 | 7.904 |
| Fresh worker, HTTP | Packed | 12.304 | 2.821 | 0.073 | 5.545 |

These are separate medians over 21 alternating pairs per state on the
same shared host. Each binary primed its own cache. Warm builds reused
the checkout after two priming runs. Each HTTP build started with a new
checkout and empty local cache. All 84 builds matched Bazel 9.3.3,
restored the write, and evaluated zero BUILD files. The packed build
won every pair. A separate 21-pair warm run under higher load measured
20.040 vs 9.445 ms, again with 21 wins.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/9ccdccf/fazel nix develop -c go test \
  -run '^$' -bench '^(BenchmarkLicenseWarm|BenchmarkFreshWorker)$/rules_license' \
  -benchtime=21x -count=1 -v ./integration
```

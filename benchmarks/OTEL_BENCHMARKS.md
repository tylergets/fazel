# OpenTelemetry Go exporter with Bazel 9

2026-12-15 20:53 UTC. Fazel `1b35c3f` and Bazel 9.3.3, median seconds over
three runs per tool and cache state. All 36 timed builds matched on 920
products by relative path, type, SHA-256, executable bits and symlink target.
Both tools built the [same observability library](../integration/otel_test.go)
and upstream OTLP/HTTP exporter using Gazelle, rules_go 0.65.0 and Go 1.27.4.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OpenTelemetry Go 1.48.0 | 920 | Cold | 52.353 | 66.997 | 1.28× |
| OpenTelemetry Go 1.48.0 | 920 | Same checkout | 0.199 | 6.970 | 34.98× |
| OpenTelemetry Go 1.48.0 | 920 | Same checkout, repeat | 0.072 | 6.198 | 85.81× |
| OpenTelemetry Go 1.48.0 | 920 | Fresh checkout, disk | 0.408 | 7.469 | 18.30× |
| OpenTelemetry Go 1.48.0 | 920 | Fresh worker, HTTP | 0.907 | 18.024 | 19.86× |
| OpenTelemetry Go 1.48.0 | 920 | Source edit | 0.421 | 6.911 | 16.42× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OpenTelemetry Go 1.48.0 | Cold | 10171.595 | 2.315 | 44012.685 | 2235.982 | 63055.281 |
| OpenTelemetry Go 1.48.0 | Same checkout | 33.365 | 3.334 | 145.411 | 2354.460 | 3222.597 |
| OpenTelemetry Go 1.48.0 | Same checkout, repeat | 28.634 | 2.966 | 28.702 | 1897.979 | 3067.262 |
| OpenTelemetry Go 1.48.0 | Fresh checkout, disk | 31.645 | 2.947 | 358.744 | 1702.237 | 4641.436 |
| OpenTelemetry Go 1.48.0 | Fresh worker, HTTP | 55.785 | 3.206 | 833.744 | 2263.209 | 14354.303 |
| OpenTelemetry Go 1.48.0 | Source edit | 29.651 | 3.077 | 378.524 | 2061.192 | 3456.218 |

## Targets

- OpenTelemetry Go 1.48.0: `//lib/observability:observability`

## Scope and method

- Run `./scripts/benchmark.sh --otel 3` at `1b35c3f`. Gazelle 0.55.0
  resolves an explicit module list with fast_imprecise and generates BUILD
  files for the OTLP/HTTP exporter, gRPC, Protobuf and their dependencies.
  The file proxy is pinned by Nix. Both tools use primed Go module and
  compiler caches for Gazelle's own bootstrap.
- Eight jobs, alternating tool order, Bazel batch mode with processwrapper
  sandboxing and a pre-extracted installation. Checkout and verification
  are untimed. HTTP workers start with empty build caches.
- Other builds ran on the host during these trials. For a direct comparison
  of the graph size change, see the [seven alternating HTTP pairs](FRESH_WORKER_BENCHMARKS.md#opentelemetry-go-exporter).
- The first same-checkout build verifies previously published Go archives,
  export data and import lists. The repeat can reuse local verification
  stamps for unchanged groups of intermediate files.
- Renaming the consumer's exported variable changes its Go export data and
  reruns one compilation. The 176 imported libraries stay cached.

## Repeated consumer edits

The Go compiler needs a private copy of the standard library on each miss.
On Linux with Btrfs, cloning verified files instead of unpacking the tree
record reduced median wall time by 44% across nine alternating pairs.

| Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `6e9f9d4` | 434.8 | 28.71 | 2.966 | 393.2 |
| `102e4b9` | 245.6 | 29.19 | 2.924 | 204.2 |

This separate benchmark changes a trailing comment in `export.go` on
each iteration. The action key changes but the Go outputs stay identical,
so all 18 builds could be compared against one sandboxed Bazel 9.3.3
build. Each matched 920 products, compiled one package, restored 181
actions and evaluated zero BUILD files. Each binary had its own warm
checkout and disk cache. The new binary finished faster in every pair
on a Ryzen 9 7940HS with eight jobs, while other builds shared the host.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/6e9f9d4/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkOpenTelemetryEdits$' \
  -benchtime=9x -count=1 -timeout=25m -v ./integration
```

## Generated Go sources

In a separate checkout of the exporter, the analysis record shrank from
14,586,409 to 5,664,252 bytes. Fazel stored 452 generated sources as
individual DEFLATE streams, reducing those files from 12,052,851 to
3,085,881 bytes. Their SHA-256 digests and modes let action hits skip
decompression. A miss can recover just the files it needs.

Median milliseconds on a Ryzen 9 7940HS, eight jobs, alternating independent
clients. All 56 timed builds matched the 920 products of sandboxed Bazel
9.3.3, restored 182 actions and evaluated zero BUILD files.

| Cache | Revision | Wall | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Warm repeat | `44b6384` | 66.51 | 27.20 | 2.919 | 27.02 |
| Warm repeat | `9d0124c` | 55.35 | 18.53 | 1.687 | 27.63 |
| Fresh worker, HTTP | `44b6384` | 596.0 | 46.92 | 2.783 | 535.5 |
| Fresh worker, HTTP | `9d0124c` | 562.1 | 28.32 | 1.686 | 525.9 |

The smaller graph finished faster in 16 of 17 warm pairs and 9 of 11
HTTP pairs. Other builds shared the host. HTTP analysis improved in all
11 pairs; most of the remaining time went to restoring action outputs.
These trials exclude initial analysis and compression.

```sh
export FAZEL_BENCHMARK_BASELINE=/absolute/path/to/44b6384/fazel
nix develop -c go test -run '^$' -bench '^BenchmarkOpenTelemetryWarm$' \
  -benchtime=17x -timeout=20m -count=1 -v ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkFreshWorker$/^OpenTelemetry' \
  -benchtime=11x -timeout=20m -count=1 -v ./integration
```

## Streaming Go output groups

Go compilation produces archives, export data and import lists together.
`340bae1` streams large groups and verifies files already in the checkout
against their shared action checksum. The [128 MiB fixture](../README.md)
isolates the peak memory effect. Here the comparison uses the real exporter
and its upstream `rules_go` compiles.

Median milliseconds over 11 alternating pairs per state, eight jobs. All
66 builds matched all 920 Bazel 9.3.3 products with zero BUILD evaluations.
Warm and HTTP builds restored 182 actions; each edit changed a comment,
reran the consumer compilation and restored 181 actions.

| State | Revision | Wall | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Warm repeat | `afff9d8` | 58.44 | 19.85 | 1.873 | 29.02 |
| Warm repeat | `340bae1` | 56.95 | 18.69 | 1.832 | 26.92 |
| Fresh worker, HTTP | `afff9d8` | 794.4 | 31.41 | 1.981 | 752.9 |
| Fresh worker, HTTP | `340bae1` | 745.6 | 30.44 | 1.830 | 707.0 |
| Consumer edit | `afff9d8` | 288.2 | 25.77 | 2.324 | 248.3 |
| Consumer edit | `340bae1` | 263.3 | 26.42 | 2.266 | 220.3 |

Streaming finished faster in eight warm pairs, six HTTP pairs and six edit
pairs. Other builds shared the host. The HTTP and edit results were close
enough that the lower medians may reflect host load.

```sh
export FAZEL_BENCHMARK_BASELINE=/absolute/path/to/afff9d8/fazel
nix develop -c go test -run '^$' -bench '^BenchmarkFreshWorker$/^OpenTelemetry' \
  -benchtime=11x -timeout=30m -count=1 -v ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkOpenTelemetry(Warm|Edits)$' \
  -benchtime=11x -timeout=30m -count=1 -v ./integration
```

## HTTP graph transfer

`52fe02c` returns the bytes already verified on download for in-memory
records with a known length up to 64 MiB. This avoids reopening and hashing
the same local record. Action outputs with a streaming destination still
use the 1 MiB threshold.

For each exporter graph above, 31 alternating pairs measured one
`Store.GetOutput` call against a loopback `Store.Handler`, starting with
an empty worker directory. The measurement includes checksum verification
and atomic disk publication, and excludes graph decoding and action
restoration. Each run checked the returned bytes and digest and read back
the disk copy offline. Both graphs transferred faster in all 31 pairs.

| Record size | Median before | Median after |
| ---: | ---: | ---: |
| 5,664,252 bytes | 17.81 ms | 12.09 ms |
| 14,586,157 bytes | 40.92 ms | 24.98 ms |

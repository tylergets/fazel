# Fresh workers with a shared HTTP cache

## Go SDK

Across seven alternating pairs, deferring Go SDK extraction until an action
miss reduced median fresh-worker wall time from 2.603 s to 772 ms. Most of
the remaining time went to restoring and publishing outputs. All 14 builds
restored nine actions, evaluated zero BUILD files and matched all 397
[generator products](GO-GENERATOR_BENCHMARKS.md) from sandboxed Bazel 9.3.3.

| Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| Before SDK packing | 2,603 | 1,815 | 52.14 | 756.4 |
| `1641b64` | 771.6 | 11.96 | 2.429 | 748.4 |

The graph stores each member's mode and SHA-256 in 36 bytes. A fresh
worker can calculate action keys without the archive. On the first miss
it verifies the archive and staged inputs before running the action.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/old/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkFreshWorker$/^rules_go' \
  -benchtime=7x -count=1 -timeout=25m -v ./integration
```

## Analysis-only archives

Fazel now skips pinned archives used only during analysis. In ten alternating
pairs, this reduced median wall time by 82% for Brotli packaging and 48% for
eight Vitest targets. Both builds finished faster in every pair.

| Workload | Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Brotli source archive | `d0c81d8` | 119.0 | 101.1 | 4.947 | 6.814 |
| Brotli source archive | `800c9ee` | 21.66 | 7.430 | 4.071 | 6.804 |
| Vitest 3.2.6 | `d0c81d8` | 355.7 | 293.5 | 4.690 | 58.50 |
| Vitest 3.2.6 | `800c9ee` | 186.4 | 122.2 | 4.137 | 54.61 |

Each trial used eight jobs, an empty local cache and a new checkout on a
Ryzen 9 7940HS running Linux. Both binaries had a populated Nix distdir
and independently primed loopback HTTP servers. Timings include the CLI,
HTTP transfers and output publication. Setup and comparisons are excluded.
Stage medians are in milliseconds and need not sum to wall time.

All 40 builds evaluated zero BUILD files and ran zero actions. Each restored
three actions for packaging or 149 for Vitest. The [benchmark](../integration/fresh_worker_test.go)
compares the three or 819 products against Bazel 9.3.3 by relative path,
type, executable bits, content digest and symlink destination.

In a separate [offline check](../integration/tar_test.go), the worker's
distdir contained only `tar_linux_amd64`. It restored the package and then
rebuilt just the archive after a release notes edit. The
[registry test](../integration/registry_test.go) replaces a rule archive's
pin without changing the root module and checks that the new rule runs.

Run `./scripts/benchmark.sh --fresh-worker 10`. To compare two revisions,
set `FAZEL_BENCHMARK_BASELINE` to the absolute path of the other binary.

## Large single-file restores

The [double-conversion workload](CONVERSION_BENCHMARKS.md) restores 22
objects, an archive and a test executable, about 42 MiB in total. Previously
the client verified large HTTP records as they arrived, then read and hashed
them again to publish the output. It now writes both private files in a
single pass and verifies the checksum before publishing either one.

| Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `434328e` | 84.51 | 1.514 | 8.822 | 67.52 |
| `32da377` | 64.60 | 1.843 | 12.65 | 43.94 |

Median wall time fell 23.6% across ten alternating pairs. The new client
finished faster in every pair. All 20 fresh workers restored 24 actions,
ran none, evaluated no BUILD files and matched Bazel 7.6.0 exactly.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/old/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkFreshWorker$/^double-conversion' \
  -benchtime=10x -count=1 -v ./integration
```

For revisions before `5565d71` that lack `--features`, select the older
workloads with `-bench '^BenchmarkFreshWorker$/^(Brotli|rules_js)'`.

## Pinned executable archives

The [rules_venv Ruff check](RUFF_BENCHMARKS.md) uses one executable from
a pinned release archive. A fresh worker used to unpack the archive and
hash Ruff before checking whether the lint result was cached. It now gets
the executable digest and mode from the verified analysis graph. An action
miss still requires the pinned archive and a verified staged executable.

| Worker | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `4f4eb6f` | 218.9 | 195.6 | 16.95 | 1.525 |
| Deferred extraction | 11.86 | 6.357 | 0.482 | 1.469 |

These are medians across 15 alternating pairs on the same Linux machine.
All 30 builds matched Bazel 9.3.3's four products, restored all four
actions and evaluated zero BUILD files. `TestVenvRuff` also checks that
the first edit rejects a corrupt release before retrying with the right one.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/old/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkFreshWorker$/Ruff' -benchtime=15x -count=1 -v ./integration
```

## Starlark C++ and Protobuf archives

The [C++ test](CONVERSION9_BENCHMARKS.md) loads a coverage script from
`rules_cc`, but with coverage off no action reads it. The [descriptor
build](DESCRIPTORS_BENCHMARKS.md) compiles one small source file from the
Protobuf archive. On a cache hit neither worker needs to extract the
archive. The descriptor worker verifies `file_concat/main.cc` if a compile
miss actually needs it.

| Workload | Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| double-conversion | `6318e59` | 119.6 | 42.78 | 15.07 | 53.51 |
| double-conversion | `e027d2a` | 79.16 | 6.614 | 14.12 | 50.71 |
| OR-Tools descriptors | `fb86dcf` | 229.8 | 213.5 | 1.355 | 9.788 |
| OR-Tools descriptors | `d2c096e` | 22.21 | 7.056 | 1.522 | 10.72 |

Both changes reduced wall time in all 15 alternating pairs. Each C++ build
restored 24 actions and matched 24 products. Each descriptor build restored
55 actions and matched 55 products.

## Pinned package downloads

A worker restoring an npm package tree from the action cache no longer
needs the tarball. The verified pin and mode replace the generated
repository's analysis-only files. Excluding the 32-byte cache checksum,
the Vitest analysis record shrank from 510,656 to 232,296 bytes and linked
TypeScript from 2,724,031 to 236,455 bytes. With all tarballs already in
the distdir, the main saving was in input verification.

| Workload | Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Vitest | `d2c096e` | 180.1 | 126.1 | 4.377 | 44.40 |
| Vitest | `770827d` | 176.3 | 125.6 | 0.702 | 45.43 |
| Linked TypeScript | `d2c096e` | 193.7 | 126.3 | 3.052 | 56.16 |
| Linked TypeScript | `770827d` | 182.8 | 121.5 | 0.222 | 55.50 |

Vitest finished faster in 11 of 15 pairs and linked TypeScript in 13 of 15.
Each restored 149 or 20 actions and matched 819 or 323 products respectively.
The [generator test](../integration/node_test.go) also removes the tarballs
and checks that a source edit still works offline.

These four comparisons used independently primed servers on a shared Linux
host. The tables report stage and wall medians in milliseconds. All 120
builds matched Bazel 9.3.3, evaluated no BUILD files and ran no actions.
To reproduce a comparison, build the baseline revision separately, check
out the second revision and select `rules_cc`, `Protobuf` or `rules_js`:

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/old/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkFreshWorker$/rules_js' -benchtime=15x -count=1 -v ./integration
```

## Repository tools and patched rules

`npm_translate_lock` runs yq, bsdtar and coreutils during analysis.
Previously a worker with a cached graph still reconstructed those tools
and applied the workspace's `rules_js` patch. Fazel now checks the pins
and patch inputs and defers extraction until an action needs the files.

| Workload | Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Vitest | `33a243f` | 338.9 | 180.7 | 0.874 | 121.6 |
| Vitest | `15a1d64` | 155.8 | 15.97 | 0.417 | 130.4 |
| Linked TypeScript | `33a243f` | 212.4 | 136.8 | 0.169 | 66.29 |
| Linked TypeScript | `15a1d64` | 95.97 | 18.55 | 0.130 | 70.06 |

These are medians from 15 alternating pairs per workload using the
`rules_js` command above. The shared host was busier during this run,
so compare revisions within each pair of rows. Vitest finished faster
in 14 pairs and linked TypeScript in all 15. All 60 builds matched
Bazel 9.3.3's 819 or 323 products, restored 149 or 20 actions and ran
no actions or BUILD evaluations.

The separate [generator test](../integration/node_test.go) starts a worker
with an empty distdir and downloads disabled. It restores all 159 actions
and compares 829 products. With just coreutils, `spawn_binary` and the
`rules_js` archive available, an input edit reruns two actions and restores
the other 157.

## TypeScript SDK directories

`rules_ts` 3.9.2 sets up TypeScript 7.0.2 and 20 native platform packages.
Previously, even when every action hit the cache, a fresh worker unpacked
the SDK and hashed the package directories. The worker now reads those
digests from the analysis graph. It also restores the patched Vite package
without fetching the original tarball.

| Worker | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `d46de98` | 4,908 | 3,784 | 133.0 | 833.3 |
| `88f6ddc` | 791.4 | 41.93 | 1.787 | 744.8 |

Median wall time fell 84% across ten alternating pairs on a shared Linux
host. The new worker finished faster in every pair. All 20 builds restored
198 actions, evaluated no BUILD files and matched all 3,539 Bazel 9.3.3
products across the target and execution configurations. Both binaries
had a populated distdir. Separately, `TestPatchedVite` restores the same
products with an empty distdir and recompiles a source edit without npm
tarballs.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/old/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkFreshWorker$/rules_ts' -benchtime=10x -count=1 -v ./integration
```

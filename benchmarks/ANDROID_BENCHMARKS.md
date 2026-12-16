# Android manifest generation with Bazel 9

2026-12-16 14:55 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds Android manifests and their checksum index from the sources pinned in [flake.lock](../flake.lock).
Both tools run the [same fixture](../integration/android_test.go) with unmodified rules_android 0.7.1. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_android 0.7.1 | 257 | Cold | 1.534884 | 6.955245 | 4.53× |
| rules_android 0.7.1 | 257 | Same checkout | 0.016906 | 5.159922 | 305.21× |
| rules_android 0.7.1 | 257 | Fresh checkout, disk | 0.063679 | 5.976488 | 93.85× |
| rules_android 0.7.1 | 257 | Fresh worker, HTTP | 0.157470 | 7.150546 | 45.41× |
| rules_android 0.7.1 | 257 | Metadata edit | 0.215680 | 5.464878 | 25.34× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_android 0.7.1 | Cold | 1300.699 | 0.114 | 121.531 | 4131.005 | 1138.975 |
| rules_android 0.7.1 | Same checkout | 8.121 | 0.099 | 3.185 | 2599.081 | 825.957 |
| rules_android 0.7.1 | Fresh checkout, disk | 12.392 | 0.152 | 43.427 | 2871.071 | 1111.956 |
| rules_android 0.7.1 | Fresh worker, HTTP | 15.607 | 0.096 | 133.079 | 4499.284 | 1372.668 |
| rules_android 0.7.1 | Metadata edit | 175.545 | 0.083 | 30.190 | 2255.544 | 1045.768 |

## Targets

- rules_android 0.7.1: `//app:index`

## Scope and method

- The full Nix compatibility suite shared the host. These timings include
  the resulting contention.
- Reproduce with `./scripts/benchmark.sh --android 3`.
- Each of 256 features uses upstream `resources.process_manifest_values` and
  `resources.generate_dummy_manifest` from rules_android 0.7.1. Bazel writes XML
  internally and caches the checksum spawn on disk and HTTP.
- Loading the package also declares 256 Android libraries. The benchmark
  stops before SDK compilation, resource packaging or dexing.
- Eight jobs, alternating tool order, batch Bazel 9.3.3 with its installation
  already extracted. Checkout and verification are untimed. Changing one
  minimum SDK version reruns one manifest write and the checksum.

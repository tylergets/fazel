# Multi-platform Go OCI builds with Bazel 9

2026-12-15 19:51 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
cross-compiles a collector for Linux AMD64 and ARM64 and builds its OCI index, layout and tarball from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/image_test.go) with upstream rules_go 0.65.0 and rules_img 0.3.28. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_go 0.65.0 + rules_img 0.3.28 | 802 | Cold | 69.842 | 63.857 | 0.91× |
| rules_go 0.65.0 + rules_img 0.3.28 | 802 | Same checkout | 0.169 | 7.804 | 46.19× |
| rules_go 0.65.0 + rules_img 0.3.28 | 802 | Fresh checkout, disk | 0.526 | 11.364 | 21.59× |
| rules_go 0.65.0 + rules_img 0.3.28 | 802 | Fresh worker, HTTP | 2.202 | 18.298 | 8.31× |
| rules_go 0.65.0 + rules_img 0.3.28 | 802 | Source edit | 0.799 | 8.298 | 10.38× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_go 0.65.0 + rules_img 0.3.28 | Cold | 7381.612 | 23.571 | 63752.069 | 3571.411 | 58541.857 |
| rules_go 0.65.0 + rules_img 0.3.28 | Same checkout | 26.118 | 3.685 | 114.981 | 1918.110 | 4315.282 |
| rules_go 0.65.0 + rules_img 0.3.28 | Fresh checkout, disk | 11.178 | 2.211 | 498.012 | 2230.652 | 6626.762 |
| rules_go 0.65.0 + rules_img 0.3.28 | Fresh worker, HTTP | 13.970 | 2.303 | 2168.202 | 2914.012 | 13845.927 |
| rules_go 0.65.0 + rules_img 0.3.28 | Source edit | 12.383 | 2.047 | 776.961 | 2102.378 | 4759.119 |

## Targets

- rules_go 0.65.0 + rules_img 0.3.28: `//maestro/otel_collector:image`, `//maestro/otel_collector:tarball`, `//maestro/otel_collector:layout`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --go-oci 3`. Build a pure Go
  collector with Go 1.27.4 for Linux AMD64 and ARM64 via image_from_binary.
  Compare the two standard libraries and binaries, execution tools, layers,
  manifests, index, OCI tarball and unpacked layout, including symlinks.
- Eight jobs, offline inputs and alternating tool order. Bazel runs in batch
  mode with processwrapper sandboxing and a pre-extracted installation.
  Checkout and verification are untimed. HTTP workers start with empty caches.
- Editing the ARM64 configuration rebuilds its binary, layer and manifest,
  then the shared index, layout and tarball.

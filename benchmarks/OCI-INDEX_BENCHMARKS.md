# Multi-platform OCI index with rules_img and Bazel 9

2026-12-15 19:12 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds an AMD64 and ARM64 image index, OCI tarball and layout from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/image_test.go), upstream rules_img 0.3.28 and its pinned Linux tool. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_img 0.3.28 OCI index | 30 | Cold | 5.038 | 12.340 | 2.45× |
| rules_img 0.3.28 OCI index | 30 | Same checkout | 0.010 | 4.842 | 496.55× |
| rules_img 0.3.28 OCI index | 30 | Fresh checkout, disk | 0.011 | 5.561 | 499.30× |
| rules_img 0.3.28 OCI index | 30 | Fresh worker, HTTP | 0.024 | 7.495 | 308.54× |
| rules_img 0.3.28 OCI index | 30 | Source edit | 0.126 | 6.520 | 51.76× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_img 0.3.28 OCI index | Cold | 4918.359 | 24.542 | 119.157 | 2944.155 | 7518.643 |
| rules_img 0.3.28 OCI index | Same checkout | 3.617 | 0.096 | 2.810 | 1755.565 | 1796.788 |
| rules_img 0.3.28 OCI index | Fresh checkout, disk | 3.398 | 0.131 | 4.004 | 1728.925 | 2234.551 |
| rules_img 0.3.28 OCI index | Fresh worker, HTTP | 9.465 | 0.123 | 7.951 | 2345.772 | 3838.819 |
| rules_img 0.3.28 OCI index | Source edit | 3.477 | 0.127 | 116.801 | 2227.520 | 2610.315 |

## Targets

- rules_img 0.3.28 OCI index: `//multi:image`, `//multi:tarball`, `//multi:layout`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --oci-index 3`. The upstream
  image_from_binary macro builds a Linux AMD64 and ARM64 index. Each
  platform selects its own script. Compare both configured output trees,
  the index, OCI tarball, unpacked blobs and relative symlinks.
- Eight jobs, offline inputs and alternating tool order. Bazel runs in batch
  mode with a pre-extracted installation. Checkout and verification are
  untimed. HTTP workers start with empty local caches.
- Editing the ARM64 script reruns its executable, layer and manifest, then
  the shared index, tarball and layout. The AMD64 branch stays cached.

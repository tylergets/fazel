# Ubuntu Jammy certificate layers with Bazel 9

2026-12-16 15:35 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
extracts a Debian package and builds an OCI image and tarball from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/image_test.go), upstream rules_img 0.3.28 and its pinned Linux tool. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_distroless 0.9.4 + rules_img 0.3.28 | 9 | Cold | 5.651 | 9.702 | 1.72× |
| rules_distroless 0.9.4 + rules_img 0.3.28 | 9 | Same checkout | 0.011 | 5.609 | 497.40× |
| rules_distroless 0.9.4 + rules_img 0.3.28 | 9 | Fresh checkout, disk | 0.014 | 6.707 | 464.79× |
| rules_distroless 0.9.4 + rules_img 0.3.28 | 9 | Fresh worker, HTTP | 0.027 | 9.586 | 358.44× |
| rules_distroless 0.9.4 + rules_img 0.3.28 | 9 | Source edit | 0.121 | 5.724 | 47.12× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_distroless 0.9.4 + rules_img 0.3.28 | Cold | 4810.754 | 25.754 | 154.741 | 3053.471 | 4784.440 |
| rules_distroless 0.9.4 + rules_img 0.3.28 | Same checkout | 4.894 | 0.135 | 0.865 | 2075.168 | 1858.293 |
| rules_distroless 0.9.4 + rules_img 0.3.28 | Fresh checkout, disk | 7.043 | 0.167 | 2.068 | 2132.035 | 2561.448 |
| rules_distroless 0.9.4 + rules_img 0.3.28 | Fresh worker, HTTP | 10.660 | 0.160 | 9.381 | 2430.133 | 5115.186 |
| rules_distroless 0.9.4 + rules_img 0.3.28 | Source edit | 6.063 | 0.120 | 106.881 | 2285.447 | 2066.013 |

## Targets

- rules_distroless 0.9.4 + rules_img 0.3.28: `//:control`, `//:image`, `//:tarball`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --jammy 3`. The upstream apt
  extension reads the Jammy amd64 package index from the 2024-03-01 03:04 UTC
  Ubuntu snapshot. Nix provides the index, ca-certificates 20211016 and tools
  offline. Fetching from Ubuntu is outside the timer.
- Both tools use eight jobs. Tool order alternates. Bazel runs in batch mode
  with a pre-extracted installation. Checkout and comparison are untimed.
  Fresh HTTP workers use empty local caches.
- Changing SSL_CERT_DIR in the image environment must change the OCI tarball
  and rerun only the manifest and tarball actions.

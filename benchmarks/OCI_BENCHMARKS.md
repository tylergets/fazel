# OCI image builds with rules_img and Bazel 9

2026-12-15 18:37 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds two image manifests and their OCI tarballs from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/image_test.go), upstream rules_img 0.3.28 and its pinned Linux tool. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_img 0.3.28 OCI images | 17 | Cold | 1.945 | 4.596 | 2.36× |
| rules_img 0.3.28 OCI images | 17 | Same checkout | 0.007 | 3.261 | 468.31× |
| rules_img 0.3.28 OCI images | 17 | Fresh checkout, disk | 0.008 | 3.559 | 451.62× |
| rules_img 0.3.28 OCI images | 17 | Fresh worker, HTTP | 0.011 | 4.642 | 407.21× |
| rules_img 0.3.28 OCI images | 17 | Source edit | 0.082 | 3.442 | 42.19× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_img 0.3.28 OCI images | Cold | 1858.548 | 18.812 | 58.238 | 1436.933 | 2243.926 |
| rules_img 0.3.28 OCI images | Same checkout | 3.127 | 0.094 | 0.329 | 1293.977 | 1101.652 |
| rules_img 0.3.28 OCI images | Fresh checkout, disk | 3.578 | 0.104 | 1.179 | 1292.438 | 1328.030 |
| rules_img 0.3.28 OCI images | Fresh worker, HTTP | 5.031 | 0.090 | 2.661 | 1403.515 | 2302.739 |
| rules_img 0.3.28 OCI images | Source edit | 3.222 | 0.106 | 73.895 | 1306.117 | 1234.667 |

## Targets

- rules_img 0.3.28 OCI images: `//maestro/otel_collector:image`, `//tools/oci/hermetic_python:image`, `//maestro/otel_collector:tarball`, `//tools/oci/hermetic_python:tarball`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --oci 3`. Each image has a generated
  entrypoint, a configuration file, a symlink and its own environment.
  Compare the two compressed layers, metadata, image JSON, digests, OCI
  tarballs, entrypoints and shared labels file. TestOCIImages separately
  checks the unpacked layouts and their relative blob links.
- Eight jobs, pinned offline inputs and alternating tool order. Bazel 9.3.3
  runs in batch mode with a pre-extracted installation. Checkout and
  verification are untimed. Fresh checkouts share disk caches; HTTP workers
  have empty disk caches and independently primed loopback servers.
- Editing only the collector configuration must change its tarball and rerun
  just its layer, manifest and tarball. Both entrypoints and the other image
  remain cached.

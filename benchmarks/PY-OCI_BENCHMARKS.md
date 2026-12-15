# Python OCI builds with rules_python and rules_img

2026-12-15 22:04 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
packages a Python executable and its runfiles as an OCI image, layout and tarball from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/image_test.go), upstream rules_img 0.3.28 and its pinned Linux tool. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_python 2.5.2 + rules_img 0.3.28 | 21 | Cold | 2.985 | 12.989 | 4.35× |
| rules_python 2.5.2 + rules_img 0.3.28 | 21 | Same checkout | 0.011 | 5.887 | 528.79× |
| rules_python 2.5.2 + rules_img 0.3.28 | 21 | Fresh checkout, disk | 0.013 | 8.089 | 630.24× |
| rules_python 2.5.2 + rules_img 0.3.28 | 21 | Fresh worker, HTTP | 0.016 | 11.860 | 720.30× |
| rules_python 2.5.2 + rules_img 0.3.28 | 21 | Source edit | 0.095 | 5.792 | 60.83× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_python 2.5.2 + rules_img 0.3.28 | Cold | 2826.660 | 27.946 | 110.631 | 3990.666 | 7366.904 |
| rules_python 2.5.2 + rules_img 0.3.28 | Same checkout | 4.858 | 0.242 | 1.788 | 2143.235 | 2282.455 |
| rules_python 2.5.2 + rules_img 0.3.28 | Fresh checkout, disk | 4.657 | 0.310 | 2.767 | 2055.448 | 4028.210 |
| rules_python 2.5.2 + rules_img 0.3.28 | Fresh worker, HTTP | 6.992 | 1.263 | 5.424 | 3178.296 | 5664.289 |
| rules_python 2.5.2 + rules_img 0.3.28 | Source edit | 4.943 | 0.353 | 86.084 | 2459.146 | 1913.024 |

## Targets

- rules_python 2.5.2 + rules_img 0.3.28: `//tools/oci/hermetic_python:image`, `//tools/oci/hermetic_python:tarball`, `//tools/oci/hermetic_python:layout`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --py-oci 3`. Upstream rules_python
  2.5.2 builds a py_binary with a py_library dependency and the runtime
  environment toolchain. The image expects Python on PATH at runtime.
  Compare the launcher, virtual environment, repository mapping, layer,
  manifest, OCI tarball and unpacked layout, including symlink destinations.
- Eight jobs and pinned offline inputs. Tool order alternates. Bazel runs
  in batch mode with a pre-extracted installation. Checkout and comparison
  are untimed. HTTP workers start with empty local caches.
- Editing the imported Python module must change the tarball and rerun
  only the layer, manifest, layout and tarball actions.

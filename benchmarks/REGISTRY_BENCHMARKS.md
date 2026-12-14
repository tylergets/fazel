# Upstream Bazel target benchmarks

2026-12-14 14:30 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| RE2 2023-09-01 + Abseil + GoogleTest + Google Benchmark | 220 | Cold | 15.565 | 20.590 | 1.32× |
| RE2 2023-09-01 + Abseil + GoogleTest + Google Benchmark | 220 | Warm disk | 0.065 | 4.041 | 62.24× |
| Bzlmod glog + gflags b3cd192 | 21 | Cold | 1.092 | 4.419 | 4.05× |
| Bzlmod glog + gflags b3cd192 | 21 | Warm disk | 0.008 | 3.259 | 389.36× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| RE2 2023-09-01 + Abseil + GoogleTest + Google Benchmark | Cold | 165.740 | 4.997 | 15397.470 | 982.123 | 18718.699 |
| RE2 2023-09-01 + Abseil + GoogleTest + Google Benchmark | Warm disk | 14.881 | 5.074 | 29.383 | 957.626 | 2220.113 |
| Bzlmod glog + gflags b3cd192 | Cold | 19.740 | 1.452 | 1065.755 | 866.092 | 2779.980 |
| Bzlmod glog + gflags b3cd192 | Warm disk | 1.434 | 0.612 | 3.663 | 871.083 | 1612.419 |

## Targets

- RE2 2023-09-01 + Abseil + GoogleTest + Google Benchmark: `//:all`
- Bzlmod glog + gflags b3cd192: `//:main`

## Scope and method

- The full RE2 2023-09-01 checkout uses its original MODULE.bazel, BUILD files
  and sources. Bazel 7.6.0 and Fazel resolve dependencies from the pinned
  Bazel Central Registry and offline archives. This includes Abseil 20230802.0,
  GoogleTest 1.14.0, Google Benchmark 1.8.2 and Skylib 1.6.1. Neither tool
  downloads during the build.
- Both receive --cxxopt=-include --cxxopt=cstdint because this Abseil release
  uses uintptr_t without including its header under GCC 16.
- The 220 files include static and shared libraries for RE2 and its test
  helpers, 20 tests, regexp_benchmark and all 195 object files, including
  external dependencies.
  Compiler dependency files, link parameters and runfiles are excluded.
- Fazel must execute all 220 actions cold and restore all 220 warm. Fresh
  Fazel caches include archive extraction and patching in cold analysis.
  Warm builds can reuse the verified repository trees.
- The unmodified bazelbuild/examples b3cd192 project uses a repository alias
  for glog 0.5.0, which in turn depends on gflags 2.2.2. Both tools use the
  pinned offline registry, its patches, and the original glog and gflags macros.
- The 21 products include five headers from glog's Starlark template rule,
  four from gflags' awk genrules, eleven C++ objects and the executable.
  Virtual include symlinks, compiler manifests, runfiles and link parameters
  are excluded. All 21 actions must restore on a warm Fazel build.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

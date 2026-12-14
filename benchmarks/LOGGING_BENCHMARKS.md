# Upstream Bazel target benchmarks

2026-12-14 14:13 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bzlmod glog + gflags b3cd192 | 21 | Cold | 1.110 | 4.363 | 3.93× |
| Bzlmod glog + gflags b3cd192 | 21 | Warm disk | 0.008 | 3.278 | 395.59× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bzlmod glog + gflags b3cd192 | Cold | 23.787 | 0.510 | 1081.384 | 861.115 | 2726.210 |
| Bzlmod glog + gflags b3cd192 | Warm disk | 1.430 | 0.522 | 3.324 | 857.499 | 1639.512 |

## Targets

- Bzlmod glog + gflags b3cd192: `//:main`

## Scope and method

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

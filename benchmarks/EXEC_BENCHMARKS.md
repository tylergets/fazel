# Upstream Bazel target benchmarks

2026-12-14 14:02 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel enum generator b3cd192 | 7 | Cold | 0.331 | 3.870 | 11.67× |
| Bazel enum generator b3cd192 | 7 | Warm disk | 0.005 | 3.613 | 674.39× |
| FlatBuffers 1.11.0 | 50 | Cold | 14.893 | 18.496 | 1.24× |
| FlatBuffers 1.11.0 | 50 | Warm disk | 0.026 | 3.353 | 130.37× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel enum generator b3cd192 | Cold | 3.448 | 0.279 | 323.426 | 1095.213 | 1998.469 |
| Bazel enum generator b3cd192 | Warm disk | 1.400 | 0.173 | 1.139 | 1114.808 | 1701.276 |
| FlatBuffers 1.11.0 | Cold | 11.434 | 2.805 | 14882.008 | 1030.361 | 16682.256 |
| FlatBuffers 1.11.0 | Warm disk | 9.987 | 2.563 | 10.964 | 1015.733 | 1546.491 |

## Targets

- Bazel enum generator b3cd192: `//generating_code:all`, `//generating_code/gen:enum_maker`
- FlatBuffers 1.11.0: `//:flatc`, `//:monster_test_cc_fbs_srcs`, `//:monster_extra_cc_fbs_srcs`

## Scope and method

- The full rules workspace from bazelbuild/examples at b3cd192 uses its
  original MODULE.bazel, BUILD files, enum_maker.bzl and Python generator.
  Both tools use the pinned local Python 3 interpreter. Bazel selects it with
  --extra_toolchains=@bazel_tools//tools/python:autodetecting_toolchain,
  --noincompatible_use_python_toolchains and --python_path.
- The seven products are values.h, values.py, both configurations of the
  Python generator, the Python consumer launcher, the C++ object and its
  linked executable. This excludes runfiles,
  compiler dependency files and link parameters.
- Fazel executes six actions cold and restores all six warm. The generator
  produces both source files in one action. Bazel creates launchers internally
  and caches generation, compilation and linking on disk.
- FlatBuffers 1.11.0 uses the upstream BUILD, build_defs.bzl and sources
  isolated by flake.nix. Its legacy Go toolchains reference a package removed
  in Bazel 7. Both tools build flatc twice: an optimized exec tool for the
  upstream genrules and a fastbuild target binary. The 50 files include both
  compilers, all 46 object files and two generated headers. The comparison
  preserves the exec configuration directory, excluding runfiles, compiler
  dependency files and link parameters. All 50 actions must restore warm.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

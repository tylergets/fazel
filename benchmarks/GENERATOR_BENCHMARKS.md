# Upstream Bazel target benchmarks

2026-12-14 13:46 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel enum generator b3cd192 | 6 | Cold | 0.283 | 3.346 | 11.82× |
| Bazel enum generator b3cd192 | 6 | Warm disk | 0.005 | 3.069 | 634.71× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel enum generator b3cd192 | Cold | 3.169 | 0.225 | 275.241 | 896.358 | 1737.037 |
| Bazel enum generator b3cd192 | Warm disk | 0.922 | 0.213 | 1.034 | 913.790 | 1432.494 |

## Targets

- Bazel enum generator b3cd192: `//generating_code:all`, `//generating_code/gen:enum_maker`

## Scope and method

- The full rules workspace from bazelbuild/examples at b3cd192 uses its
  original MODULE.bazel, BUILD files, enum_maker.bzl and Python generator.
  Both tools use the pinned local Python 3 interpreter. Bazel selects it with
  --extra_toolchains=@bazel_tools//tools/python:autodetecting_toolchain,
  --noincompatible_use_python_toolchains and --python_path.
- The six products are values.h, values.py, the generator and consumer Python
  launchers, the C++ object and its linked executable. This excludes runfiles,
  compiler dependency files and link parameters.
- Fazel executes five actions cold and restores all five warm. The generator
  produces both source files in one action. Bazel creates launchers internally
  and caches generation, compilation and linking on disk.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

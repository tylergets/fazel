# Upstream Bazel target benchmarks

2026-12-14 15:02 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| SQLite 3.49.1 | 5 | Cold | 3.967 | 7.194 | 1.81× |
| SQLite 3.49.1 | 5 | Warm disk | 0.017 | 3.343 | 193.53× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| SQLite 3.49.1 | Cold | 49.097 | 5.700 | 3908.565 | 1124.457 | 5328.162 |
| SQLite 3.49.1 | Warm disk | 3.332 | 5.718 | 5.169 | 1131.620 | 1429.335 |

## Targets

- SQLite 3.49.1: `@sqlite3//:sqlite3`, `@sqlite3//:shell`, `@sqlite3//:sqlite3ext`

## Scope and method

- A one-line consumer MODULE.bazel requests sqlite3 3.49.1. Both tools
  build all three targets listed in the Bazel Central Registry presubmit
  using the original SQLite amalgamation ZIP and registry BUILD.bazel and
  MODULE.bazel overlays. Nix pins the registry, archive and toolchains.
- Compare both PIC objects, the static and shared libraries and the SQLite
  shell. All five Fazel actions must restore on a fresh warm build.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

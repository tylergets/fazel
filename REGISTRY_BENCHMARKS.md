# Upstream Bazel target benchmarks

2026-12-14 13:28 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| RE2 2023-09-01 + Abseil + GoogleTest | 166 | Cold | 13.206 | 17.603 | 1.33× |
| RE2 2023-09-01 + Abseil + GoogleTest | 166 | Warm disk | 0.046 | 3.632 | 78.42× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| RE2 2023-09-01 + Abseil + GoogleTest | Cold | 197.804 | 12.182 | 12977.207 | 841.088 | 15691.354 |
| RE2 2023-09-01 + Abseil + GoogleTest | Warm disk | 15.015 | 4.472 | 18.025 | 860.201 | 2074.771 |

## Targets

- RE2 2023-09-01 + Abseil + GoogleTest: `//:re2`, `//:re2_test`, `//:dfa_test`, `//:parse_test`, `//:set_test`, `//:regexp_test`

## Scope and method

- The full RE2 2023-09-01 checkout uses its original MODULE.bazel, BUILD files
  and sources. Bazel 7.6.0 and Fazel resolve dependencies from the pinned
  Bazel Central Registry and offline archives. This includes Abseil 20230802.0,
  GoogleTest 1.14.0 and Skylib 1.6.1. Neither tool downloads during the build.
- Both receive --cxxopt=-include --cxxopt=cstdint because this Abseil release
  uses uintptr_t without including its header under GCC 16.
- The 166 files include the static and shared RE2 libraries, five test
  executables and all 159 object files, including external dependencies.
  Compiler dependency files, link parameters and runfiles are excluded.
- Fazel must execute all 166 actions cold and restore all 166 warm. Fresh
  Fazel caches include archive extraction and patching in cold analysis.
  Warm builds can reuse the verified repository trees.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

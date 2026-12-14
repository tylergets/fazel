# Starlark providers and transitive files

2026-12-14 14:07 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools run the original provider examples and a synthetic graph using the same upstream library rule. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel provider rules b3cd192 | 4 | Cold | 0.127 | 3.586 | 28.24× |
| Bazel provider rules b3cd192 | 4 | Warm disk | 0.006 | 3.521 | 608.70× |
| 2,048 layered libraries | 1 | Cold | 0.290 | 3.408 | 11.74× |
| 2,048 layered libraries | 1 | Warm disk | 0.014 | 3.024 | 212.67× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel provider rules b3cd192 | Cold | 73.494 | 0.137 | 49.531 | 1277.902 | 1516.102 |
| Bazel provider rules b3cd192 | Warm disk | 1.608 | 0.265 | 0.931 | 1285.972 | 1456.955 |
| 2,048 layered libraries | Cold | 57.817 | 4.194 | 218.314 | 1141.606 | 1324.912 |
| 2,048 layered libraries | Warm disk | 4.077 | 4.814 | 2.613 | 1122.615 | 1102.851 |

## Targets

- Bazel provider rules b3cd192: `//depsets:d`, `//mandatory_provider:n`, `//optional_provider:n`
- 2,048 layered libraries: `//layer127:bundle`

## Scope and method

- The unmodified rules workspace at bazelbuild/examples b3cd192 uses
  rules_python 0.25.0 from the offline registry. Its Python compiler reads
  seven source files through a diamond. We compare the exec launcher, its
  concatenated output and the two sums from the provider examples. Bazel
  handles the launcher and sums internally. Fazel restores all four actions.
- The synthetic graph adds 128 packages of 16 libraries to a separate copy
  of that workspace. Each library uses the original depsets/foo.bzl rule.
  Each layer after the first depends on overlapping pairs in the previous
  layer. A genrule concatenates all 2,048 sources in depset order.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

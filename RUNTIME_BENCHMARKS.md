# Upstream Bazel target benchmarks

2026-12-14 14:20 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel executable and test rules b3cd192 | 9 | Cold | 0.263 | 3.655 | 13.89× |
| Bazel executable and test rules b3cd192 | 9 | Warm disk | 0.006 | 3.446 | 579.17× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel executable and test rules b3cd192 | Cold | 14.195 | 0.162 | 244.308 | 1207.536 | 1690.445 |
| Bazel executable and test rules b3cd192 | Warm disk | 1.576 | 0.184 | 0.982 | 1217.071 | 1439.850 |

## Targets

- Bazel executable and test rules b3cd192: `//executable:bazel_haikus`, `//test_rule:80columns`, `//runfiles:e`, `//runfiles:bin`, `//expand_template:hello`

## Scope and method

- The original bazelbuild/examples rules workspace at b3cd192 generates a
  fortune script and its data, a line-length test, two shell executables and
  a library script, plus a C++ source, object and binary via rules_cc 0.0.9.
- Bazel uses the Nix shell wrapper for the fortune rule's run_shell command.
  All nine files are compared. Fazel restores all nine actions warm.
  Program invocation and test execution are outside the build timings.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

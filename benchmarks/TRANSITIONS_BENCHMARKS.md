# Upstream Bazel target benchmarks

2026-12-14 15:17 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel configuration transitions b3cd192 | 11 | Cold | 0.271 | 3.734 | 13.78× |
| Bazel configuration transitions b3cd192 | 11 | Warm disk | 0.006 | 3.422 | 572.42× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel configuration transitions b3cd192 | Cold | 9.091 | 0.216 | 257.082 | 1106.398 | 1832.187 |
| Bazel configuration transitions b3cd192 | Warm disk | 1.342 | 0.165 | 1.190 | 1106.124 | 1517.795 |

## Targets

- Bazel configuration transitions b3cd192: `//cc_binary_selectable_copts:app_with_feature1`, `//cc_binary_selectable_copts:app_with_feature2`, `//cc_test:my-test`, `//transition_on_native_flag:all`, `//multi_arch_binary:foo`, `//attaching_transitions_to_rules:tee`, `//read_attr_in_transition:do-transition`, `//read_attr_in_transition:dont-do-transition`

## Scope and method

- Build ten targets from six packages in the original bazelbuild/examples
  configurations workspace. Skylib 1.7.1 supplies the build setting rules.
  The CPU and provider examples run during analysis and produce no files.
- Compare two wrapper binaries plus nine products in three transitioned
  output trees, including their configuration fingerprints. A shared C++
  library compiles twice with different feature defines. The test wrapper
  transitions test_arg. Both tools use the pinned shell PATH for run_shell.
  Running the binaries and test is outside the build timings.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

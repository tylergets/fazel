# Starlark C++ tests with double-conversion and Bazel 9

2026-12-15 16:46 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the upstream //:cctest target from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD and rules_cc 0.2.30. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| double-conversion 3.3.0 + rules_cc 0.2.30 | 24 | Cold | 4.295 | 9.135 | 2.13× |
| double-conversion 3.3.0 + rules_cc 0.2.30 | 24 | Same checkout | 0.034 | 6.243 | 186.15× |
| double-conversion 3.3.0 + rules_cc 0.2.30 | 24 | Fresh checkout, disk | 0.050 | 5.613 | 111.45× |
| double-conversion 3.3.0 + rules_cc 0.2.30 | 24 | Fresh worker, HTTP | 0.083 | 8.940 | 107.32× |
| double-conversion 3.3.0 + rules_cc 0.2.30 | 24 | Source edit | 0.495 | 5.884 | 11.89× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| double-conversion 3.3.0 + rules_cc 0.2.30 | Cold | 1958.158 | 9.764 | 2304.060 | 2214.297 | 5916.188 |
| double-conversion 3.3.0 + rules_cc 0.2.30 | Same checkout | 3.807 | 4.192 | 21.063 | 2168.837 | 2514.714 |
| double-conversion 3.3.0 + rules_cc 0.2.30 | Fresh checkout, disk | 4.137 | 17.163 | 23.592 | 1623.308 | 2610.004 |
| double-conversion 3.3.0 + rules_cc 0.2.30 | Fresh worker, HTTP | 6.590 | 17.655 | 53.183 | 3151.672 | 4690.906 |
| double-conversion 3.3.0 + rules_cc 0.2.30 | Source edit | 3.762 | 4.222 | 482.341 | 1524.510 | 2451.708 |

## Targets

- double-conversion 3.3.0 + rules_cc 0.2.30: `//:cctest`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --conversion9 3`. Nix adds the
  [module manifest](../integration/cc9/MODULE.bazel) to double-conversion v3.3.0.
  Both tools run the original BUILD through rules_cc 0.2.30, including the
  Starlark cc_library and cc_test implementations. Disabling supports_start_end_lib
  makes the link consume a static archive. Verification runs all 84 tests.
- Cold starts with empty action caches. Same checkout and source edit reuse
  the original workspace. Fresh checkout uses the warm disk cache. Fresh
  worker uses a new local cache and a separately seeded loopback HTTP cache
  for each tool. Both tools restore 24 actions from HTTP.
- Inlining the offset in cached-powers.cc reruns one compile, the archive
  and the final link. Both tools reuse the other 21 objects.
- Both use eight jobs and offline dependencies. Bazel 9.3.3 uses batch mode,
  local execution, --dynamic_mode=off and a pre-extracted installation.
  Tool order alternates by round. Source copying and verification are untimed.

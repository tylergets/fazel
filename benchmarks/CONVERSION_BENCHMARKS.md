# C++ archive linking with double-conversion 3.3.0

2026-12-15 14:06 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the upstream //:cctest target from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| double-conversion 3.3.0 | 24 | Cold | 1.680 | 4.576 | 2.72× |
| double-conversion 3.3.0 | 24 | Same checkout | 0.027 | 2.039 | 75.61× |
| double-conversion 3.3.0 | 24 | Fresh checkout, disk | 0.045 | 3.078 | 68.03× |
| double-conversion 3.3.0 | 24 | Fresh worker, HTTP | 0.068 | 3.187 | 46.65× |
| double-conversion 3.3.0 | 24 | Source edit | 0.347 | 2.447 | 7.04× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| double-conversion 3.3.0 | Cold | 8.247 | 17.136 | 1650.465 | 865.333 | 3027.196 |
| double-conversion 3.3.0 | Same checkout | 0.588 | 5.233 | 18.136 | 826.441 | 549.774 |
| double-conversion 3.3.0 | Fresh checkout, disk | 0.784 | 17.235 | 23.516 | 896.627 | 1422.480 |
| double-conversion 3.3.0 | Fresh worker, HTTP | 2.059 | 16.799 | 43.099 | 879.171 | 1554.338 |
| double-conversion 3.3.0 | Source edit | 0.573 | 4.172 | 337.703 | 833.119 | 952.966 |

## Targets

- double-conversion 3.3.0: `//:cctest`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --conversion 3`. Both tools use eight jobs,
  Nix GCC, Bazel's fastbuild defaults and `--features=-supports_start_end_lib`.
  The original rules_cc targets produce 22 PIC objects, libdouble-conversion.a
  and cctest. All 84 tests run after every build, outside the timer.
- Cold uses empty action caches. Same checkout and the source edit reuse
  the cold checkout and outputs. Fresh checkout has only the warm disk cache.
  Fresh worker has an empty local cache and a loopback HTTP cache seeded
  independently for each tool. Both tools restore all 24 actions there.
- The edit inlines the offset in cached-powers.cc. One compile, the archive
  and the link rerun; the other 21 object files are reused.
- Bazel 7.6.0 runs in batch mode with --dynamic_mode=off, local execution
  and a pre-extracted installation. Both tools use offline dependencies.
  Tool order alternates by round. Source copying and verification are untimed.

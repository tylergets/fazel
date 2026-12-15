# C++ archive linking with double-conversion 3.3.0

2026-12-15 14:02 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the upstream //:cctest target from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| double-conversion 3.3.0 | 24 | Cold | 1.777 | 4.807 | 2.70× |
| double-conversion 3.3.0 | 24 | Same checkout | 0.028 | 2.039 | 72.25× |
| double-conversion 3.3.0 | 24 | Fresh checkout, disk | 0.043 | 2.869 | 66.83× |
| double-conversion 3.3.0 | 24 | Fresh worker, HTTP | 0.091 | 3.113 | 34.12× |
| double-conversion 3.3.0 | 24 | Source edit | 0.379 | 2.448 | 6.45× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| double-conversion 3.3.0 | Cold | 8.314 | 9.450 | 1737.753 | 852.821 | 3295.715 |
| double-conversion 3.3.0 | Same checkout | 0.564 | 4.836 | 19.629 | 808.065 | 535.130 |
| double-conversion 3.3.0 | Fresh checkout, disk | 0.637 | 16.153 | 21.814 | 867.898 | 1316.994 |
| double-conversion 3.3.0 | Fresh worker, HTTP | 1.729 | 17.148 | 66.680 | 880.232 | 1574.656 |
| double-conversion 3.3.0 | Source edit | 0.574 | 4.914 | 370.060 | 822.285 | 962.910 |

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

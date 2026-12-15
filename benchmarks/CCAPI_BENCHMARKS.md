# Starlark compilation and archive linking with rules_cc 0.0.14

2026-12-15 14:26 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the upstream //examples/my_c_archive:main target from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_cc 0.0.14 | 5 | Cold | 0.068181 | 3.585206 | 52.58× |
| rules_cc 0.0.14 | 5 | Same checkout | 0.003998 | 2.674074 | 668.79× |
| rules_cc 0.0.14 | 5 | Fresh checkout, disk | 0.004406 | 2.706580 | 614.26× |
| rules_cc 0.0.14 | 5 | Fresh worker, HTTP | 0.007206 | 2.851109 | 395.65× |
| rules_cc 0.0.14 | 5 | Source edit | 0.048692 | 2.108537 | 43.30× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_cc 0.0.14 | Cold | 18.378 | 0.156 | 46.640 | 988.401 | 1643.802 |
| rules_cc 0.0.14 | Same checkout | 0.690 | 0.142 | 0.515 | 1014.227 | 512.835 |
| rules_cc 0.0.14 | Fresh checkout, disk | 0.828 | 0.145 | 0.832 | 882.345 | 1163.330 |
| rules_cc 0.0.14 | Fresh worker, HTTP | 1.929 | 0.145 | 1.636 | 914.977 | 1255.194 |
| rules_cc 0.0.14 | Source edit | 0.695 | 0.136 | 44.455 | 807.609 | 637.543 |

## Targets

- rules_cc 0.0.14: `//examples/my_c_archive:main`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --ccapi 3`. Nix uses the pinned
  registry to fetch rules_cc 0.0.14 and bazel_skylib 1.6.1. A standalone
  WORKSPACE loads the original my_c_compile and my_c_archive packages.
- Both Starlark rules call cc_common.configure_features. The custom
  compile produces object.o. The archive rule combines archive.a with
  a native cc_library through CcInfo. A native cc_binary links main.
  The comparison includes all three objects, the archive and the executable.
  Each executable must exit successfully outside the timed interval.
- Cold starts with empty action caches. Same checkout and source edit reuse
  the cold workspace. Fresh checkout uses the warm disk cache. Fresh worker
  uses a new local cache and a separately seeded loopback HTTP server for
  each tool. Both restore all five actions from HTTP.
- The edit makes foo.c read its result from a volatile local. The custom
  compile, archive and final link rerun; both native objects are reused.
- Both tools use eight jobs, offline dependencies and Nix GCC. Bazel 7.6.0
  runs in batch mode with --dynamic_mode=off, local execution and a
  pre-extracted installation. Tool order alternates by round.

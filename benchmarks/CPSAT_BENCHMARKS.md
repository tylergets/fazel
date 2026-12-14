# Upstream Bazel target benchmarks

2026-12-14 17:31 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 CP-SAT | 333 | Cold | 84.677 | 95.549 | 1.13× |
| OR-Tools 9.11 CP-SAT | 333 | Warm disk | 0.112 | 4.853 | 43.17× |
| OR-Tools 9.11 CP-SAT | 333 | Runner edit | 5.331 | 9.902 | 1.86× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 CP-SAT | Cold | 355.244 | 13.006 | 84301.686 | 1437.031 | 93173.761 |
| OR-Tools 9.11 CP-SAT | Warm disk | 23.334 | 15.012 | 66.085 | 1478.144 | 2478.733 |
| OR-Tools 9.11 CP-SAT | Runner edit | 15.974 | 13.965 | 5291.777 | 1466.694 | 7628.729 |

## Targets

- OR-Tools 9.11 CP-SAT: `//ortools/sat:sat_runner`

## Scope and method

- Build the upstream OR-Tools 9.11 sat_runner binary, including the CP-SAT
  solver, presolve, search and linear relaxations. Nix copies the original
  packages and supplies the root module, protoc and protobuf 27.5 runtime.
- Compile Abseil 20240722.0 and zlib 1.3.1 from the offline registry. Both
  tools use rules_cc 0.0.9, rules_proto 6.0.0-rc1 and the Linux C++17 flags.
- Compare 307 objects, seven generated C++ source/header pairs, 11 copied
  zlib headers and the linked executable. All 316 actions must hit warm.
- After every build run an integer optimization model with a unique optimum
  and a second model with no feasible solution. Check exit codes and response
  files outside the timings. The source edit enables tightened domains in
  the response and requires only the runner object and executable to rebuild.
- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

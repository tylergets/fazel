# Upstream Bazel target benchmarks

2026-12-14 17:04 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 GLOP | 227 | Cold | 20.239 | 26.081 | 1.29× |
| OR-Tools 9.11 GLOP | 227 | Warm disk | 0.059 | 4.154 | 69.95× |
| OR-Tools 9.11 GLOP | 227 | Objective edit | 2.732 | 6.752 | 2.47× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 GLOP | Cold | 280.772 | 7.081 | 19957.392 | 1089.393 | 24213.864 |
| OR-Tools 9.11 GLOP | Warm disk | 18.919 | 8.348 | 24.492 | 1086.370 | 2207.397 |
| OR-Tools 9.11 GLOP | Objective edit | 19.224 | 9.011 | 2701.002 | 1088.776 | 4861.799 |

## Targets

- OR-Tools 9.11 GLOP: `//ortools/glop/samples:simple_glop_program_cc`

## Scope and method

- Build the original OR-Tools 9.11 simple_glop_program_cc example through
  its code_sample_cc macro, including the GLOP presolver and revised simplex
  implementation. Nix supplies a root module and unmodified upstream packages.
- Compile Abseil 20240722.0 and zlib 1.3.1 from the offline registry. Use
  rules_cc 0.0.9, rules_proto 6.0.0-rc1 and Nix protobuf 27.5. Both tools
  use the upstream Linux C++17 flags and Bazel's fastbuild configuration.
- Compare 209 objects, 11 copied zlib headers, three generated C++ pairs and
  the executable. Run both binaries outside the timings and check the optimum
  at x = y = 1. Changing the objective from 3x + y to 5x + y changes the
  optimum from 4 to 6, recompiles the sample and relinks (212 of 214 hits).
- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

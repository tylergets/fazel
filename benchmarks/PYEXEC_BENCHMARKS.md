# OR-Tools Python executables with Bazel 9

2026-12-15 17:27 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the MathOpt binary and test with their generated Python bindings from the sources pinned in [flake.lock](../flake.lock).
Both tools use upstream rules_python 2.5.2 and the Protobuf 36.2 compiler toolchain. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 Python executables | 119 | Cold | 1.420 | 9.637 | 6.78× |
| OR-Tools 9.11 Python executables | 119 | Same checkout | 0.018 | 6.349 | 352.97× |
| OR-Tools 9.11 Python executables | 119 | Fresh checkout, disk | 0.033 | 6.789 | 202.84× |
| OR-Tools 9.11 Python executables | 119 | Fresh worker, HTTP | 0.066 | 11.316 | 171.90× |
| OR-Tools 9.11 Python executables | 119 | Source edit | 0.447 | 5.494 | 12.30× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 Python executables | Cold | 904.599 | 8.111 | 509.416 | 3363.870 | 4533.542 |
| OR-Tools 9.11 Python executables | Same checkout | 6.163 | 2.317 | 4.845 | 2545.318 | 2197.773 |
| OR-Tools 9.11 Python executables | Fresh checkout, disk | 13.178 | 4.983 | 9.033 | 1797.148 | 3538.948 |
| OR-Tools 9.11 Python executables | Fresh worker, HTTP | 16.529 | 7.005 | 29.513 | 3366.390 | 5507.483 |
| OR-Tools 9.11 Python executables | Source edit | 4.496 | 1.760 | 432.101 | 1963.831 | 2259.577 |

## Targets

- OR-Tools 9.11 Python executables: `//:consumer`, `//:consumer_test`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --pyexec 3`. The [fixture](../integration/pyproto)
  builds a py_binary and py_test using 51 generated Python module/stub pairs.
  The test's data dependency serializes a MathOpt SolveRequest. The benchmark
  times builds; TestPyExecutables separately runs both launchers.
- Eight jobs, offline inputs, local execution and alternating tool order. Bazel
  runs in batch mode with a pre-extracted installation. Checkout and product
  verification are untimed. Workspace-specific runfiles trees and manifests
  are excluded. Comparison includes both virtual environments, interpreter
  symlinks, bootstraps and build data.
- Cold caches start empty. The same checkout and GLPK edit reuse the cold
  workspace. A fresh checkout reuses disk; a fresh HTTP worker starts with
  empty disk caches and an independently primed loopback server.
- Bazel caches 53 spawns on disk and HTTP. Fazel caches 68 actions including
  the virtual import and launcher products. The GLPK field edit reruns three
  protoc actions and the serializer, and must change the generated type stub.

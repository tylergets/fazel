# OR-Tools Python bindings with Protobuf 36.2 and Bazel 9

2026-12-15 16:56 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
generates Python modules and type stubs and runs a MathOpt consumer from the sources pinned in [flake.lock](../flake.lock).
Both tools use upstream py_proto_library, rules_python and the prebuilt protoc toolchain. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 + rules_python 2.5.2 | 105 | Cold | 1.909 | 7.067 | 3.70× |
| OR-Tools 9.11 + rules_python 2.5.2 | 105 | Same checkout | 0.020 | 6.518 | 327.13× |
| OR-Tools 9.11 + rules_python 2.5.2 | 105 | Fresh checkout, disk | 0.029 | 5.634 | 196.68× |
| OR-Tools 9.11 + rules_python 2.5.2 | 105 | Fresh worker, HTTP | 0.058 | 12.221 | 209.87× |
| OR-Tools 9.11 + rules_python 2.5.2 | 105 | Source edit | 0.872 | 7.738 | 8.88× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 + rules_python 2.5.2 | Cold | 1280.578 | 5.523 | 602.923 | 2321.612 | 3525.245 |
| OR-Tools 9.11 + rules_python 2.5.2 | Same checkout | 7.623 | 4.054 | 3.467 | 2120.806 | 3001.373 |
| OR-Tools 9.11 + rules_python 2.5.2 | Fresh checkout, disk | 7.918 | 3.271 | 6.758 | 1857.743 | 2739.156 |
| OR-Tools 9.11 + rules_python 2.5.2 | Fresh worker, HTTP | 7.460 | 8.008 | 28.036 | 4016.551 | 5801.446 |
| OR-Tools 9.11 + rules_python 2.5.2 | Source edit | 9.336 | 3.772 | 851.304 | 2217.444 | 3001.435 |

## Targets

- OR-Tools 9.11 + rules_python 2.5.2: `//:request`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --pyproto 3`. The [Nix fixture](../integration/proto.nix)
  derives BUILD declarations from 49 OR-Tools schemas and two well-known types.
  MathOpt reaches model.proto through a source-less library and a virtual import.
- Protobuf's Python aspect generates 51 module/stub pairs. A consumer uses
  PyInfo imports and default runfiles to serialize and parse a SolveRequest
  with Nix Python and the pinned pure Python protobuf 7.36.2 wheel.
- Eight jobs, offline inputs, local execution, alternating tool order and
  batch Bazel with a pre-extracted installation. Checkout and comparison
  are untimed. Cold starts empty. Same checkout and source edit reuse the
  original workspace. Fresh checkout reuses disk; the HTTP worker has an
  empty disk cache and an independently primed loopback server.
- Bazel caches 53 spawns and creates the virtual import internally. Fazel
  caches all 54 actions. The GLPK edit reruns three protoc actions and the
  Python consumer. The harness verifies that the GLPK type stub changes.

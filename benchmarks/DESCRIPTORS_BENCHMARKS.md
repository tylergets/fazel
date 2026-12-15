# OR-Tools schema generation with Protobuf 36.2 and Bazel 9

2026-12-15 16:42 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the same descriptor set from the sources pinned in [flake.lock](../flake.lock).
Both tools use Protobuf's Starlark rules and prebuilt protoc toolchain. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 + Protobuf 36.2 | 55 | Cold | 3.614 | 10.817 | 2.99× |
| OR-Tools 9.11 + Protobuf 36.2 | 55 | Same checkout | 0.022 | 5.086 | 230.80× |
| OR-Tools 9.11 + Protobuf 36.2 | 55 | Fresh checkout, disk | 0.023 | 6.701 | 292.21× |
| OR-Tools 9.11 + Protobuf 36.2 | 55 | Fresh worker, HTTP | 0.033 | 8.822 | 269.01× |
| OR-Tools 9.11 + Protobuf 36.2 | 55 | Source edit | 0.059 | 4.956 | 83.35× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 + Protobuf 36.2 | Cold | 2667.864 | 1.674 | 926.506 | 3049.238 | 6170.252 |
| OR-Tools 9.11 + Protobuf 36.2 | Same checkout | 10.744 | 0.663 | 4.813 | 1814.517 | 2211.978 |
| OR-Tools 9.11 + Protobuf 36.2 | Fresh checkout, disk | 10.252 | 1.808 | 6.173 | 1691.435 | 3614.066 |
| OR-Tools 9.11 + Protobuf 36.2 | Fresh worker, HTTP | 11.360 | 1.565 | 15.793 | 2374.597 | 5325.118 |
| OR-Tools 9.11 + Protobuf 36.2 | Source edit | 5.089 | 0.377 | 48.476 | 1724.086 | 2223.379 |

## Targets

- OR-Tools 9.11 + Protobuf 36.2: `//:ortools`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --descriptors 3`. Nix copies all 49
  OR-Tools 9.11 schemas and two well-known types from the protoc 36.2 ZIP.
  It generates Bazel 9 declarations from the import edges. The original
  OR-Tools BUILD files run separately in the [Bazel 7 suite](PROTO_BENCHMARKS.md).
- The upstream proto_library and proto_descriptor_set rules select protoc,
  validate its version and compile the C++ file_concat tool in exec mode.
  Comparison includes 51 descriptors, the merged ortools.pb, the validation
  output and both the object and binary for file_concat.
- Cold starts with empty action caches. Same checkout and the source edit
  reuse that workspace. Fresh checkout reuses the disk cache. Fresh worker
  has an empty local cache and a separately seeded loopback HTTP cache.
  Both tools restore all 55 actions. Adding a field to GlpkParametersProto
  reruns GLPK, parameters, RPC and the final merge.
- Both use eight jobs and offline dependencies. Bazel runs in batch mode
  with local execution, a pre-extracted installation and a Nix shell with
  grep for the compiler version check. Tool order alternates by round.
  Checkout creation and product comparisons are untimed.

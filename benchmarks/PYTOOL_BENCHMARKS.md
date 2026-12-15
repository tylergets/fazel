# OR-Tools Python action tool with Bazel 9

2026-12-15 18:44 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds and runs a Python tool with generated MathOpt bindings from the sources pinned in [flake.lock](../flake.lock).
Both tools use rules_python 2.5.2 and the Protobuf 36.2 toolchain. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 Python action tool | 111 | Cold | 1.924 | 8.119 | 4.22× |
| OR-Tools 9.11 Python action tool | 111 | Same checkout | 0.011 | 4.153 | 384.99× |
| OR-Tools 9.11 Python action tool | 111 | Fresh checkout, disk | 0.026 | 6.134 | 239.23× |
| OR-Tools 9.11 Python action tool | 111 | Fresh worker, HTTP | 0.032 | 8.596 | 265.39× |
| OR-Tools 9.11 Python action tool | 111 | Source edit | 0.489 | 4.458 | 9.12× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 Python action tool | Cold | 1087.736 | 2.842 | 534.835 | 3031.820 | 4327.725 |
| OR-Tools 9.11 Python action tool | Same checkout | 4.145 | 1.151 | 2.341 | 1659.327 | 1455.140 |
| OR-Tools 9.11 Python action tool | Fresh checkout, disk | 7.856 | 3.816 | 10.395 | 1732.446 | 3216.540 |
| OR-Tools 9.11 Python action tool | Fresh worker, HTTP | 6.825 | 3.136 | 18.753 | 2562.942 | 3449.634 |
| OR-Tools 9.11 Python action tool | Source edit | 4.642 | 1.400 | 473.970 | 1640.987 | 1768.077 |

## Targets

- OR-Tools 9.11 Python action tool: `//:report`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --pytool 3`. The [fixture](../integration/pyproto)
  runs an exec-configured py_binary in a Starlark action to serialize a
  MathOpt request. The tool uses a Nix Python runtime and 51 generated
  module/stub pairs. Compare report.bin and all 110 execution products,
  including the launcher and relative interpreter link.
- Eight jobs and offline inputs. Bazel runs in batch mode with a pre-extracted
  installation. Tool order alternates. Checkout and verification are untimed.
  The same checkout and edit reuse the cold build. A fresh checkout shares
  disk caches; the HTTP worker starts with empty disk caches and a separately
  primed loopback server.
- The Python source is a tool runfile. Changing the model name must rerun
  only the serializer and change the serialized output.

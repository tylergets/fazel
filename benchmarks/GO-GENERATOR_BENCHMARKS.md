# Go OpenAPI generator with rules_go and Bazel 9

2026-12-15 18:32 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds a Go library, an execution-configured binary and its generated schema from the sources pinned in [flake.lock](../flake.lock).
Both tools build the [same fixture](../integration/go_sdk_test.go) with upstream rules_go 0.65.0 and Go 1.27.4. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_go 0.65.0 OpenAPI generator | 397 | Cold | 71.278 | 70.311 | 0.99× |
| rules_go 0.65.0 OpenAPI generator | 397 | Same checkout | 0.182 | 6.786 | 37.36× |
| rules_go 0.65.0 OpenAPI generator | 397 | Fresh checkout, disk | 0.617 | 10.023 | 16.23× |
| rules_go 0.65.0 OpenAPI generator | 397 | Fresh worker, HTTP | 0.816 | 11.979 | 14.67× |
| rules_go 0.65.0 OpenAPI generator | 397 | Source edit | 0.544 | 5.633 | 10.35× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_go 0.65.0 OpenAPI generator | Cold | 4237.783 | 1.962 | 65211.101 | 1286.753 | 67915.784 |
| rules_go 0.65.0 OpenAPI generator | Same checkout | 11.806 | 55.310 | 99.638 | 1979.996 | 3490.649 |
| rules_go 0.65.0 OpenAPI generator | Fresh checkout, disk | 21.899 | 54.930 | 519.052 | 1532.118 | 5644.215 |
| rules_go 0.65.0 OpenAPI generator | Fresh worker, HTTP | 13.411 | 2.258 | 793.050 | 1669.123 | 8677.497 |
| rules_go 0.65.0 OpenAPI generator | Source edit | 11.838 | 33.007 | 483.802 | 1507.424 | 3130.881 |

## Targets

- rules_go 0.65.0 OpenAPI generator: `//:schema`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --go-generator 3`. A small Go API library
  supplies the version printed by a Go binary that a genrule runs to create
  schema.json. Products include the builder, standard library and tool links.
- Eight jobs and offline inputs. Bazel runs in batch mode with a pre-extracted
  installation and processwrapper-sandbox so the Go builder sees only declared
  SDK sources. Tool order alternates. Checkout and verification are untimed.
- Cold caches start empty. The same checkout and source edit reuse the original
  workspace. The fresh checkout shares disk caches. The HTTP worker has empty
  disk caches and a separately primed loopback server.
- Bazel caches six spawns on disk and HTTP. Fazel caches nine actions including
  the package list and two links. Changing the API version from 3.1.0 to 3.1.1
  must rerun two compiles, the link and the generator and change schema.json.

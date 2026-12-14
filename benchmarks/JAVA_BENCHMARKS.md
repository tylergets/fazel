# Upstream Bazel target benchmarks

2026-12-14 15:41 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel Java tutorial b3cd192 | 8 | Cold | 2.239 | 6.670 | 2.98× |
| Bazel Java tutorial b3cd192 | 8 | Warm disk | 0.129 | 4.079 | 31.72× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel Java tutorial b3cd192 | Cold | 7.102 | 0.182 | 2227.321 | 1113.058 | 4776.851 |
| Bazel Java tutorial b3cd192 | Warm disk | 1.404 | 0.162 | 122.587 | 1117.804 | 2230.476 |

## Targets

- Bazel Java tutorial b3cd192: `//:all`

## Scope and method

- Build the root package of bazelbuild/examples/java-tutorial at b3cd192.
  Its original BUILD loads java_binary from rules_java 7.11.1. The separate
  cmdline exercise references a greeter target absent from the upstream BUILD.
- Both tools target Java 17 with the Nix OpenJDK 21 local runtime and
  JavaBuilder 13.8. Both compile and run rules_java's DumpPlatformClassPath.
- Compare the launcher, application JAR, native header JAR, dependency and
  manifest protos, two toolchain classes and the 139,500,648-byte platform
  JAR. Exclude JavaBuilder scratch directories, runfiles and parameter files.
  Fazel runs four actions cold and must restore all four warm.
- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

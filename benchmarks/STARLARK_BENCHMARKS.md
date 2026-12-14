# Upstream Bazel target benchmarks

2026-12-14 16:18 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel Starlark Java 7.6.0 | 124 | Cold | 8.445 | 16.677 | 1.97× |
| Bazel Starlark Java 7.6.0 | 124 | Warm disk | 0.157 | 4.344 | 27.59× |
| Bazel Starlark Java 7.6.0 | 124 | JUnit implementation edit | 0.147 | 4.334 | 29.40× |
| Bazel Starlark Java 7.6.0 | 124 | Processor edit | 4.305 | 10.148 | 2.36× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel Starlark Java 7.6.0 | Cold | 32.761 | 9.849 | 8394.624 | 1113.980 | 14794.125 |
| Bazel Starlark Java 7.6.0 | Warm disk | 12.561 | 10.946 | 127.591 | 1116.077 | 2451.824 |
| Bazel Starlark Java 7.6.0 | JUnit implementation edit | 4.619 | 10.146 | 129.842 | 1113.999 | 2462.415 |
| Bazel Starlark Java 7.6.0 | Processor edit | 4.381 | 9.703 | 4285.216 | 1092.653 | 7975.742 |

## Targets

- Bazel Starlark Java 7.6.0: `//src/test/java/net/starlark/java/spelling:SpellCheckerTest`, `//src/test/java/net/starlark/java/syntax:SyntaxTests`, `//src/test/java/net/starlark/java/eval:EvalTests`, `//src/test/java/net/starlark/java/eval:ScriptTest`

## Scope and method

- Build the interpreter and four test targets from Bazel 7.6.0. Nix copies
  the original Java packages and BUILD files, provides a root module and
  binds 17 JARs from Bazel's maven_install.json using java_import.
  Both tools use Bazel's default interface JARs, Turbine for source
  dependencies, JavaBuilder 13.8 and the pinned OpenJDK 21.
- The 124 products include 29 native objects, the upstream ijar executable,
  17 target and six exec interface JARs, five generated source JARs, four
  test launchers and both platform JARs. The upstream packages compile 124
  distinct Java sources. Test execution is outside the timer.
- Each edit starts from the original sources in a fresh checkout with warm
  disk caches. Changing a JUnit status message reruns one ijar action but
  leaves its interface and all 124 outputs unchanged (75 Fazel cache hits).
  Changing a diagnostic in StarlarkMethodProcessor reruns its compiler and
  four consumers (71 hits). Both tools run processors from full JARs.
- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

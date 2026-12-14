# Upstream Bazel target benchmarks

2026-12-14 16:02 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel Starlark Java 7.6.0 | 71 | Cold | 6.617 | 14.970 | 2.26× |
| Bazel Starlark Java 7.6.0 | 71 | Warm disk | 0.146 | 4.375 | 29.90× |
| Bazel Starlark Java 7.6.0 | 71 | Processor edit | 4.430 | 10.349 | 2.34× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel Starlark Java 7.6.0 | Cold | 22.417 | 9.095 | 6580.948 | 1127.502 | 13042.200 |
| Bazel Starlark Java 7.6.0 | Warm disk | 4.493 | 8.865 | 127.231 | 1098.798 | 2476.527 |
| Bazel Starlark Java 7.6.0 | Processor edit | 2.641 | 8.503 | 4414.615 | 1108.106 | 8422.332 |

## Targets

- Bazel Starlark Java 7.6.0: `//src/test/java/net/starlark/java/spelling:SpellCheckerTest`, `//src/test/java/net/starlark/java/syntax:SyntaxTests`, `//src/test/java/net/starlark/java/eval:EvalTests`, `//src/test/java/net/starlark/java/eval:ScriptTest`

## Scope and method

- Build the interpreter and four test targets from Bazel 7.6.0. Nix copies
  the original Java packages and BUILD files, provides a root module and
  binds 17 JARs from Bazel's maven_install.json using java_import.
  Both tools use full imported JARs (Bazel --nouse_ijars), Turbine for
  source dependencies, JavaBuilder 13.8 and the pinned OpenJDK 21.
- The 71 files include 13 exec products, all five generated source JARs,
  four test launchers and both platform JARs. The upstream packages
  compile 124 distinct Java sources. Test execution is outside the timer.
- Each edit changes a diagnostic in StarlarkMethodProcessor in a fresh
  checkout with warm disk caches. Its compiler and four consumers must
  rerun, with 18 other Fazel actions restored. Check all outputs against
  the edited Bazel build, including the processor implementation JAR.
- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

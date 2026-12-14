# Upstream Bazel target benchmarks

2026-12-14 14:47 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel executable and test rules b3cd192 | 9 | Cold | 0.259 | 3.572 | 13.81× |
| Bazel executable and test rules b3cd192 | 9 | Warm disk | 0.005 | 3.345 | 609.10× |
| Bazel Make variables b3cd192 | 10 | Cold | 0.273 | 3.366 | 12.33× |
| Bazel Make variables b3cd192 | 10 | Warm disk | 0.004 | 3.063 | 722.85× |
| Bazel shell generators b3cd192 | 9 | Cold | 0.013 | 3.320 | 261.80× |
| Bazel shell generators b3cd192 | 9 | Warm disk | 0.005 | 3.309 | 702.28× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel executable and test rules b3cd192 | Cold | 13.920 | 0.176 | 240.768 | 1145.772 | 1651.100 |
| Bazel executable and test rules b3cd192 | Warm disk | 1.458 | 0.265 | 1.101 | 1186.446 | 1436.092 |
| Bazel Make variables b3cd192 | Cold | 1.008 | 0.131 | 267.796 | 934.589 | 1650.882 |
| Bazel Make variables b3cd192 | Warm disk | 0.482 | 0.181 | 0.943 | 945.861 | 1363.564 |
| Bazel shell generators b3cd192 | Cold | 1.490 | 0.140 | 7.590 | 1040.921 | 1532.867 |
| Bazel shell generators b3cd192 | Warm disk | 0.549 | 0.210 | 0.874 | 1028.107 | 1520.261 |

## Targets

- Bazel executable and test rules b3cd192: `//executable:bazel_haikus`, `//test_rule:80columns`, `//runfiles:e`, `//runfiles:bin`, `//expand_template:hello`
- Bazel Make variables b3cd192: `//testapp:all`
- Bazel shell generators b3cd192: `//computed_dependencies:hash`, `//computed_dependencies:hash_no_space`, `//computed_dependencies:hash_no_comments`, `//actions_run:sh`

## Scope and method

- The original bazelbuild/examples rules workspace at b3cd192 generates a
  fortune script and its data, a line-length test, two shell executables and
  a library script, plus a C++ source, object and binary via rules_cc 0.0.9.
- Bazel uses the Nix shell wrapper for the fortune rule's run_shell command.
  All nine files are compared. Fazel restores all nine actions warm.
  Program invocation and test execution are outside the build timings.
- The complete make-variables workspace builds testapp:all. Its five genrules
  produce six files with predefined variables, paths and a custom variable
  from a Starlark TemplateVariableInfo provider. The comparison also checks
  the app binary and its object in both target and exec configurations.
- The shell generators compute three hashes and concatenate HTML. Both tools
  use the original BUILD and .bzl files. Nix replaces only three interpreter
  lines so the scripts can find grep, tr and cat in an empty action environment.
  The comparison includes two intermediate files and the three executable
  symlinks, checking their checkout-relative targets, modes and script bytes.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

# Upstream Bazel target benchmarks

2026-12-14 14:58 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bazel executable and test rules b3cd192 | 9 | Cold | 0.252 | 3.635 | 14.44× |
| Bazel executable and test rules b3cd192 | 9 | Warm disk | 0.005 | 3.314 | 622.58× |
| Bazel Make variables b3cd192 | 10 | Cold | 0.268 | 3.349 | 12.50× |
| Bazel Make variables b3cd192 | 10 | Warm disk | 0.004 | 3.120 | 699.82× |
| Bazel shell generators b3cd192 | 9 | Cold | 0.013 | 3.353 | 262.85× |
| Bazel shell generators b3cd192 | 9 | Warm disk | 0.005 | 3.311 | 705.11× |
| Skylib native binaries and copies 1.4.2 | 27 | Cold | 0.754 | 3.903 | 5.18× |
| Skylib native binaries and copies 1.4.2 | 27 | Warm disk | 0.012 | 3.122 | 256.09× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bazel executable and test rules b3cd192 | Cold | 14.538 | 0.160 | 232.796 | 1165.910 | 1673.174 |
| Bazel executable and test rules b3cd192 | Warm disk | 1.477 | 0.195 | 0.997 | 1135.777 | 1406.503 |
| Bazel Make variables b3cd192 | Cold | 1.129 | 0.139 | 263.019 | 930.479 | 1646.692 |
| Bazel Make variables b3cd192 | Warm disk | 0.461 | 0.149 | 0.872 | 971.618 | 1378.505 |
| Bazel shell generators b3cd192 | Cold | 1.626 | 0.202 | 7.907 | 1038.885 | 1552.369 |
| Bazel shell generators b3cd192 | Warm disk | 0.552 | 0.200 | 0.830 | 1059.699 | 1522.472 |
| Skylib native binaries and copies 1.4.2 | Cold | 10.977 | 0.231 | 737.796 | 1018.282 | 2100.889 |
| Skylib native binaries and copies 1.4.2 | Warm disk | 1.661 | 0.227 | 7.160 | 1006.549 | 1333.888 |

## Targets

- Bazel executable and test rules b3cd192: `//executable:bazel_haikus`, `//test_rule:80columns`, `//runfiles:e`, `//runfiles:bin`, `//expand_template:hello`
- Bazel Make variables b3cd192: `//testapp:all`
- Bazel shell generators b3cd192: `//computed_dependencies:hash`, `//computed_dependencies:hash_no_space`, `//computed_dependencies:hash_no_comments`, `//actions_run:sh`
- Skylib native binaries and copies 1.4.2: `//tests/native_binary:all`, `//tests/copy_file:file_deps`, `//tests/copy_file:copy_gen`, `//tests/copy_file:copy_gen_symlink`, `//tests/copy_file:bin_src`, `//tests/copy_file:bin_gen`, `//tests/copy_file:bin_src_symlink`, `//tests/copy_file:bin_gen_symlink`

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
- Skylib wraps C++ binaries and shell scripts with native_binary, native_test
  and copy_file. The 27 products include links to sources and generated files.
  Six hard copies explicitly disable caching and run again on warm builds.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

# Upstream Bazel target benchmarks

2026-12-14 13:12 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| RE2 2022-06-01 | 29 | Cold | 4.087 | 7.256 | 1.78× |
| RE2 2022-06-01 | 29 | Warm disk | 0.019 | 3.001 | 158.61× |
| Brotli 1.1.0 | 7 | Cold | 1.225 | 4.192 | 3.42× |
| Brotli 1.1.0 | 7 | Warm disk | 0.017 | 3.003 | 178.91× |
| FlatBuffers 1.11.0 | 3 | Cold | 5.067 | 17.911 | 3.54× |
| FlatBuffers 1.11.0 | 3 | Warm disk | 0.018 | 3.012 | 169.02× |
| Bazel Skylib 1.4.2 | 3 | Cold | 0.052 | 2.961 | 57.07× |
| Bazel Skylib 1.4.2 | 3 | Warm disk | 0.005 | 2.849 | 609.30× |
| Bazel rule examples c511c5d | 8 | Cold | 0.008 | 1.840 | 230.77× |
| Bazel rule examples c511c5d | 8 | Warm disk | 0.004 | 1.724 | 411.61× |
| Bazel runfiles 7.6.0 | 4 | Cold | 0.657 | 3.447 | 5.25× |
| Bazel runfiles 7.6.0 | 4 | Warm disk | 0.005 | 2.804 | 590.13× |
| rules_nodejs 6.3.3 fixture | 1 | Cold | 0.006 | 1.751 | 291.95× |
| rules_nodejs 6.3.3 fixture | 1 | Warm disk | 0.004 | 1.744 | 464.60× |
| Bzlmod data c511c5d | 2 | Cold | 0.009 | 2.186 | 251.26× |
| Bzlmod data c511c5d | 2 | Warm disk | 0.005 | 1.972 | 359.44× |
| Bzlmod toolchain c511c5d | 1 | Cold | 0.005 | 2.225 | 455.20× |
| Bzlmod toolchain c511c5d | 1 | Warm disk | 0.004 | 2.223 | 530.13× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| RE2 2022-06-01 | Cold | 2.974 | 2.943 | 4076.892 | 898.611 | 5728.753 |
| RE2 2022-06-01 | Warm disk | 1.659 | 2.895 | 11.006 | 875.704 | 1473.577 |
| Brotli 1.1.0 | Cold | 1.886 | 4.402 | 1203.716 | 868.678 | 2721.067 |
| Brotli 1.1.0 | Warm disk | 1.111 | 4.306 | 7.783 | 882.505 | 1408.970 |
| FlatBuffers 1.11.0 | Cold | 2.152 | 2.462 | 5056.848 | 879.450 | 16400.881 |
| FlatBuffers 1.11.0 | Warm disk | 1.459 | 2.258 | 11.209 | 860.366 | 1497.813 |
| Bazel Skylib 1.4.2 | Cold | 0.711 | 0.128 | 47.195 | 885.438 | 1403.190 |
| Bazel Skylib 1.4.2 | Warm disk | 0.378 | 0.105 | 0.756 | 875.549 | 1328.675 |
| Bazel rule examples c511c5d | Cold | 1.250 | 0.065 | 4.187 | 858.250 | 304.692 |
| Bazel rule examples c511c5d | Warm disk | 0.463 | 0.117 | 0.762 | 874.341 | 238.442 |
| Bazel runfiles 7.6.0 | Cold | 0.614 | 0.498 | 652.337 | 890.154 | 1881.164 |
| Bazel runfiles 7.6.0 | Warm disk | 0.311 | 0.842 | 1.341 | 892.598 | 1236.088 |
| rules_nodejs 6.3.3 fixture | Cold | 0.494 | 0.014 | 2.495 | 850.007 | 271.663 |
| rules_nodejs 6.3.3 fixture | Warm disk | 0.271 | 0.012 | 0.215 | 852.973 | 268.698 |
| Bzlmod data c511c5d | Cold | 0.784 | 0.884 | 4.227 | 1136.412 | 377.186 |
| Bzlmod data c511c5d | Warm disk | 0.420 | 0.991 | 0.344 | 1017.540 | 318.047 |
| Bzlmod toolchain c511c5d | Cold | 0.867 | 0.008 | 0.194 | 993.079 | 569.707 |
| Bzlmod toolchain c511c5d | Warm disk | 0.445 | 0.007 | 0.157 | 1025.062 | 556.170 |

## Targets

- RE2 2022-06-01: `//:all`
- Brotli 1.1.0: `//:brotli_inc`, `//:brotlicommon`, `//:brotlidec`, `//:brotlienc`, `//:brotli`
- FlatBuffers 1.11.0: `//:flatc`, `//:monster_test_cc_fbs_srcs`, `//:monster_extra_cc_fbs_srcs`
- Bazel Skylib 1.4.2: `//tests/expand_template:filled_template`, `//tests/expand_template:test`
- Bazel rule examples c511c5d: `//actions_write:hello`, `//implicit_output:build_hash`, `//predeclared_outputs:animal_hashes`, `//shell_command:all`
- Bazel runfiles 7.6.0: `//tools/cpp/runfiles:srcs_for_embedded_tools`, `//tools/cpp/runfiles:runfiles`
- rules_nodejs 6.3.3 fixture: `//packages/runfiles/test:_test_fixture.md.generated_file_suffix`
- Bzlmod data c511c5d: `//:all`
- Bzlmod toolchain c511c5d: `//:get_sh_path`

## Scope and method

- RE2: the full root package (//:all), including 20 test binaries, the benchmark
  executable and four libraries in both static and shared form.
- Brotli: the CLI and all four C library targets, including one header-only
  library. The release's separate dictionary filegroup references a missing
  dictionary.bin and is excluded from both builds.
- Both Bzlmod examples use complete, unmodified project directories, including
  MODULE.bazel, with Bazel 7.6.0 selected via USE_BAZEL_VERSION. The data
  example imports two CSVs through module extensions and a local override.
  The toolchain example generates a repository from MY_SHELL_BIN_PATH and
  writes the selected shell path. Bazel handles that write internally, so
  the warm disk cache applies only to Fazel for this workload.
- The remaining five workloads use [isolated upstream packages](../flake.nix). Nix copies
  the original BUILD files, macros and sources, retaining only the workspace
  name to avoid fetching unrelated development SDKs. No replacement rules.
- FlatBuffers builds the schema compiler and uses its flatbuffer_cc_library
  macro to generate two headers. Bazel builds flatc separately for the host
  and target; Fazel reuses the same local compiler for both.
- Bazel's runfiles package produces two rewritten sources and two libraries.
  The rules_nodejs genrule is a small startup and cache baseline, not a Node build.
- Skylib's expand_template rule writes YAML and a header consumed by a C++
  test. Bazel classifies template expansion as internal, so its disk hits
  cover compilation and linking.
- The Bazel examples run four packages of custom Starlark rules. They produce
  checksums, a manifest and text files. Bazel's shell wrapper supplies the
  pinned PATH even to run_shell actions that omit the default environment.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

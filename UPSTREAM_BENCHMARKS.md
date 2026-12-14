# Upstream Bazel target benchmarks

2026-12-14 12:50 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| RE2 2022-06-01 | 29 | Cold | 4.066 | 7.980 | 1.96× |
| RE2 2022-06-01 | 29 | Warm disk | 0.043 | 3.074 | 71.12× |
| Brotli 1.1.0 | 7 | Cold | 1.263 | 4.280 | 3.39× |
| Brotli 1.1.0 | 7 | Warm disk | 0.034 | 3.019 | 90.02× |
| FlatBuffers 1.11.0 | 3 | Cold | 5.364 | 20.388 | 3.80× |
| FlatBuffers 1.11.0 | 3 | Warm disk | 0.041 | 3.171 | 77.71× |
| Bazel Skylib 1.4.2 | 3 | Cold | 0.052 | 3.294 | 62.76× |
| Bazel Skylib 1.4.2 | 3 | Warm disk | 0.004 | 2.976 | 740.77× |
| Bazel rule examples c511c5d | 8 | Cold | 0.008 | 1.876 | 233.21× |
| Bazel rule examples c511c5d | 8 | Warm disk | 0.004 | 1.792 | 441.53× |
| Bazel runfiles 7.6.0 | 4 | Cold | 0.660 | 3.591 | 5.44× |
| Bazel runfiles 7.6.0 | 4 | Warm disk | 0.008 | 2.825 | 360.00× |
| rules_nodejs 6.3.3 fixture | 1 | Cold | 0.005 | 1.813 | 342.01× |
| rules_nodejs 6.3.3 fixture | 1 | Warm disk | 0.004 | 1.764 | 454.54× |

## Targets

- RE2 2022-06-01: `//:all`
- Brotli 1.1.0: `//:brotli_inc`, `//:brotlicommon`, `//:brotlidec`, `//:brotlienc`, `//:brotli`
- FlatBuffers 1.11.0: `//:flatc`, `//:monster_test_cc_fbs_srcs`, `//:monster_extra_cc_fbs_srcs`
- Bazel Skylib 1.4.2: `//tests/expand_template:filled_template`, `//tests/expand_template:test`
- Bazel rule examples c511c5d: `//actions_write:hello`, `//implicit_output:build_hash`, `//predeclared_outputs:animal_hashes`, `//shell_command:all`
- Bazel runfiles 7.6.0: `//tools/cpp/runfiles:srcs_for_embedded_tools`, `//tools/cpp/runfiles:runfiles`
- rules_nodejs 6.3.3 fixture: `//packages/runfiles/test:_test_fixture.md.generated_file_suffix`

## Scope and method

- RE2: the full root package (//:all), including 20 test binaries, the benchmark
  executable and four libraries in both static and shared form.
- Brotli: the CLI and all four C library targets, including one header-only
  library. The release's separate dictionary filegroup references a missing
  dictionary.bin and is excluded from both builds.
- The other workloads use [isolated upstream packages](flake.nix). Nix copies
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

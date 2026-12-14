# Full C and C++ package benchmarks

2026-12-14 12:19 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh copy of the unmodified sources pinned in [flake.lock](flake.lock).
The harness checks SHA-256 and executable bits for all listed products after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| RE2 2022-06-01 | 29 | Cold | 4.181 | 8.016 | 1.92× |
| RE2 2022-06-01 | 29 | Warm disk | 0.035 | 3.072 | 87.34× |
| Brotli 1.1.0 | 7 | Cold | 1.300 | 4.290 | 3.30× |
| Brotli 1.1.0 | 7 | Warm disk | 0.049 | 2.994 | 60.98× |

- RE2: the full root package (//:all), including 20 test binaries, the benchmark
  executable and four libraries in both static and shared form.
- Brotli: the CLI and all four C library targets, including one header-only
  library. The release's separate dictionary filegroup references a missing
  dictionary.bin and is excluded from both builds.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

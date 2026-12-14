# Upstream Bazel target benchmarks

2026-12-14 14:33 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks regular
file type, relative path, SHA-256 and executable bits after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Bzlmod package manager b3cd192 | 1 | Cold | 0.084 | 2.180 | 25.88× |
| Bzlmod package manager b3cd192 | 1 | Warm disk | 0.005 | 2.112 | 460.92× |
| Bzlmod development dependencies b3cd192 | 1 | Cold | 0.090 | 2.128 | 23.62× |
| Bzlmod development dependencies b3cd192 | 1 | Warm disk | 0.005 | 2.105 | 437.67× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Bzlmod package manager b3cd192 | Cold | 76.181 | 0.104 | 4.514 | 868.203 | 552.860 |
| Bzlmod package manager b3cd192 | Warm disk | 0.572 | 0.120 | 0.330 | 874.519 | 506.958 |
| Bzlmod development dependencies b3cd192 | Cold | 81.963 | 0.137 | 4.052 | 915.154 | 460.079 |
| Bzlmod development dependencies b3cd192 | Warm disk | 1.119 | 0.052 | 0.195 | 934.967 | 421.154 |

## Targets

- Bzlmod package manager b3cd192: `//:all`
- Bzlmod development dependencies b3cd192: `//:all`

## Scope and method

- Both upstream MODULE.bazel files reference the original sibling librarian
  module. Its Starlark extension runs librarian.py to select editions across
  modules and its repository rule runs the same Python tool to fetch each book.
- The development dependency case excludes a transitive dev-only tag. Each
  project's genrule assembles the two books into a single artifact. Warm Fazel
  builds reuse the generated repositories and restore the genrule output.
- Both tools use the pinned Nix GCC toolchain. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.

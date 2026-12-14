# Brotli source packaging with Bazel 9

2026-12-14 22:48 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream tar.bzl macro and toolchains. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| Brotli 1.1.0 source archive | 3 | Cold | 0.219 | 4.133 | 18.87× |
| Brotli 1.1.0 source archive | 3 | Warm disk | 0.021 | 3.294 | 154.60× |
| Brotli 1.1.0 source archive | 3 | Release notes edit | 0.033 | 3.357 | 100.72× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Brotli 1.1.0 source archive | Cold | 184.821 | 12.343 | 17.381 | 1269.424 | 1989.801 |
| Brotli 1.1.0 source archive | Warm disk | 3.934 | 11.912 | 2.325 | 1110.282 | 1247.642 |
| Brotli 1.1.0 source archive | Release notes edit | 3.717 | 11.959 | 12.767 | 1134.938 | 1351.048 |

## Targets

- Brotli 1.1.0 source archive: `//:bundle`

## Scope and method

- [Fixture](../integration/tar_test.go): tar.bzl 0.10.4 generates the mtree
  manifest and invokes upstream bsdtar 3.8.1-3 on the Brotli C sources,
  headers, release notes and a generated version file.
- Each round starts with empty caches and a populated offline distdir.
  The warm build restores all three Fazel actions in a fresh checkout.
  Editing the release notes changes only the archive; the version and
  path-only manifest must still hit.
- Bazel 9.3.3 runs in batch mode with local execution and a pre-extracted
  installation. Tool order alternates. Timings exclude workspace setup
  and product checks.

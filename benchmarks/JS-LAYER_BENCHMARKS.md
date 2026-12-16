# JavaScript image layers with rules_js and Bazel 9

2026-12-16 13:40 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds five image layers for a Vitest runner from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/node_test.go), rules_js 3.6.1 and tar.bzl 0.10.4. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest layers | 824 | Cold | 1.423 | 7.752 | 5.45× |
| rules_js 3.6.1 + Vitest layers | 824 | Same checkout | 0.033 | 3.412 | 103.69× |
| rules_js 3.6.1 + Vitest layers | 823 | Fresh checkout, disk | 0.082 | 5.358 | 65.21× |
| rules_js 3.6.1 + Vitest layers | 823 | Fresh worker, HTTP | 0.204 | 8.239 | 40.36× |
| rules_js 3.6.1 + Vitest layers | 824 | Source edit | 0.108 | 3.952 | 36.45× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest layers | Cold | 1089.920 | 4.155 | 360.510 | 3013.799 | 3368.814 |
| rules_js 3.6.1 + Vitest layers | Same checkout | 4.924 | 0.085 | 24.130 | 1174.967 | 1406.305 |
| rules_js 3.6.1 + Vitest layers | Fresh checkout, disk | 8.105 | 0.101 | 65.691 | 1346.552 | 3082.314 |
| rules_js 3.6.1 + Vitest layers | Fresh worker, HTTP | 12.296 | 0.181 | 184.043 | 3186.694 | 4098.067 |
| rules_js 3.6.1 + Vitest layers | Source edit | 5.344 | 0.137 | 96.633 | 1199.420 | 1795.661 |

## Targets

- rules_js 3.6.1 + Vitest layers: `//app:layers`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --js-layer 3`. Upstream js_image_layer
  packages a js_binary, Vitest 3.2.6 and its pnpm-linked dependencies.
  The Node executable is a wrapper around Nix Node, so the layers depend
  on that store path at runtime. Compare all five uncompressed tar files,
  their mtree and unused-input lists, npm trees, links and repository mapping.
- Bazel consumes the splitter's own unused-inputs list in memory on fresh
  disk and HTTP hits. Those rows count the 823 shared outputs. Compare each
  against the cold Bazel build and all 824 Fazel outputs against that build.
- Eight jobs, pinned offline inputs and alternating tool order. Bazel runs in
  batch mode with a pre-extracted installation. Checkout and comparisons are
  untimed. HTTP workers start with empty local caches.
- The entry-point edit changes the Vitest worker count. Only the source copy
  and app archive should rerun. The benchmark checks that the app tar changes.

# Vitest launcher builds with Bazel 9

2026-12-14 18:32 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/js.nix). The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Cold | 0.774 | 6.753 | 8.72× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Warm disk | 0.017 | 5.223 | 299.65× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Test source edit | 0.027 | 5.357 | 201.98× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Coreutils version edit | 0.242 | 4.028 | 16.65× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Original toolchain | 0.015 | 4.095 | 275.11× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | Cold | 742.848 | 9.278 | 16.141 | 2715.126 | 2884.615 |
| rules_js 3.6.1 + Vitest 3.2.6 | Warm disk | 10.710 | 0.776 | 2.582 | 1676.814 | 2366.963 |
| rules_js 3.6.1 + Vitest 3.2.6 | Test source edit | 7.069 | 0.644 | 15.262 | 1727.635 | 2337.826 |
| rules_js 3.6.1 + Vitest 3.2.6 | Coreutils version edit | 210.319 | 9.001 | 17.288 | 1324.412 | 1678.317 |
| rules_js 3.6.1 + Vitest 3.2.6 | Original toolchain | 8.960 | 0.620 | 1.867 | 1270.319 | 1794.790 |

## Targets

- rules_js 3.6.1 + Vitest 3.2.6: `//:vitest_0`, `//:vitest_1`, `//:vitest_2`, `//:vitest_3`, `//:vitest_4`, `//:vitest_5`, `//:vitest_6`, `//:vitest_7`

## Scope and method

- Both tools build eight js_test targets with the upstream rules_js 3.6.1
  rules and lockfile-pinned Vitest. The rules_nodejs and bazel_lib extensions
  register toolchains. The root overrides Node.js with the Nix runtime.
  bazel_lib extracts the official uutils coreutils 0.5.0 Linux x86-64 archive.
  The fixture patches launcher shebangs for the Nix sandbox. Bazel 9.3.3
  runs in batch mode with local execution and a fresh output base. Bazel
  itself is pre-extracted. All dependencies are available offline.
- The products are eight launchers, eight test files, a shared entry point
  and a shared js_library source. Runfiles trees and manifests are excluded.
  Fazel restores 18 actions warm and 17 after one test file changes. Switching
  coreutils to 0.1.0 from the original sources invalidates analysis and all
  ten copies, while the eight launchers still hit. Returning to 0.5.0 must
  reuse the original analysis and all 18 actions. Bazel expands templates
  internally and can cache the ten file copies on disk.
- Each round starts with empty action and repository caches. The warm and
  edit builds reuse these caches. Tool order alternates across rounds.
  Timings exclude workspace setup, output comparison and test execution.

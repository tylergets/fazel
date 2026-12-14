# Vitest launcher builds with Bazel 9

2026-12-14 18:40 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/js.nix). The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Cold | 0.608 | 6.473 | 10.65× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Warm disk | 0.012 | 4.113 | 342.91× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Test source edit | 0.039 | 6.057 | 157.10× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Coreutils version edit | 0.332 | 5.707 | 17.16× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Original toolchain | 0.014 | 5.781 | 419.05× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 18 | Cold | 3.941 | 11.877 | 3.01× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 18 | Warm disk | 0.052 | 7.299 | 140.74× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 18 | Test source edit | 0.049 | 4.945 | 100.73× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 18 | Coreutils version edit | 0.330 | 5.120 | 15.51× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 18 | Original toolchain | 0.025 | 5.011 | 200.23× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | Cold | 578.951 | 9.298 | 15.470 | 2719.767 | 2579.231 |
| rules_js 3.6.1 + Vitest 3.2.6 | Warm disk | 6.624 | 0.581 | 1.327 | 1295.986 | 1773.517 |
| rules_js 3.6.1 + Vitest 3.2.6 | Test source edit | 13.340 | 0.629 | 19.694 | 1937.360 | 2534.752 |
| rules_js 3.6.1 + Vitest 3.2.6 | Coreutils version edit | 297.419 | 9.838 | 18.066 | 2102.364 | 1931.789 |
| rules_js 3.6.1 + Vitest 3.2.6 | Original toolchain | 9.238 | 0.502 | 1.387 | 2268.696 | 2291.912 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Cold | 3897.212 | 10.146 | 24.942 | 2853.719 | 7447.554 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Warm disk | 44.057 | 0.655 | 2.523 | 1943.225 | 2856.898 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Test source edit | 29.395 | 0.993 | 15.559 | 1711.461 | 2277.050 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Coreutils version edit | 297.982 | 8.919 | 16.793 | 1576.711 | 2747.108 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Original toolchain | 19.170 | 1.224 | 1.224 | 1543.010 | 2080.167 |

## Targets

- rules_js 3.6.1 + Vitest 3.2.6: `//:vitest_0`, `//:vitest_1`, `//:vitest_2`, `//:vitest_3`, `//:vitest_4`, `//:vitest_5`, `//:vitest_6`, `//:vitest_7`
- rules_js 3.6.1 + Vitest 3.2.6 + Node SDK: `//:vitest_0`, `//:vitest_1`, `//:vitest_2`, `//:vitest_3`, `//:vitest_4`, `//:vitest_5`, `//:vitest_6`, `//:vitest_7`

## Scope and method

- Both tools build eight js_test targets with the upstream rules_js 3.6.1
  rules and lockfile-pinned Vitest. The rules_nodejs and bazel_lib extensions
  register toolchains. The first fixture uses the Nix Node.js runtime.
  The Node SDK variant uses the official Node.js 22.23.4 Linux archive,
  including npm and headers, without any toolchain repository overrides.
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

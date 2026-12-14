# Vitest launcher builds with Bazel 9

2026-12-14 18:08 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/js.nix). The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Cold | 0.992 | 8.084 | 8.15× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Warm disk | 0.026 | 5.735 | 223.68× |
| rules_js 3.6.1 + Vitest 3.2.6 | 18 | Test source edit | 0.030 | 5.710 | 188.64× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | Cold | 965.182 | 1.672 | 14.916 | 3191.145 | 3243.254 |
| rules_js 3.6.1 + Vitest 3.2.6 | Warm disk | 16.267 | 0.912 | 3.903 | 2032.405 | 2098.165 |
| rules_js 3.6.1 + Vitest 3.2.6 | Test source edit | 16.407 | 1.293 | 8.471 | 2007.392 | 2138.681 |

## Targets

- rules_js 3.6.1 + Vitest 3.2.6: `//:vitest_0`, `//:vitest_1`, `//:vitest_2`, `//:vitest_3`, `//:vitest_4`, `//:vitest_5`, `//:vitest_6`, `//:vitest_7`

## Scope and method

- Both tools build eight js_test targets with the upstream rules_js 3.6.1
  rules, Nix Node.js and coreutils toolchains and lockfile-pinned Vitest.
  The fixture patches launcher shebangs for the Nix sandbox. Bazel 9.3.3
  runs in batch mode with local execution and a fresh output base. Bazel
  itself is pre-extracted. All dependencies are available offline.
- The products are eight launchers, eight test files, a shared entry point
  and a shared js_library source. Runfiles trees and manifests are excluded.
  Fazel restores 18 actions warm and 17 after one test file changes. Bazel
  expands templates internally and can cache the ten file copies on disk.
- Each round starts with empty action and repository caches. The warm and
  edit builds reuse these caches. Tool order alternates across rounds.
  Timings exclude workspace setup, output comparison and test execution.

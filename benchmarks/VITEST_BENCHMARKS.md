# Linked Vitest builds with Bazel 9

2026-12-14 19:21 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same fixture](../integration/js.nix). The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | 819 | Cold | 1.190 | 6.402 | 5.38× |
| rules_js 3.6.1 + Vitest 3.2.6 | 819 | Warm disk | 0.052 | 4.227 | 81.56× |
| rules_js 3.6.1 + Vitest 3.2.6 | 819 | Test source edit | 0.064 | 4.198 | 65.66× |
| rules_js 3.6.1 + Vitest 3.2.6 | 819 | Coreutils version edit | 0.891 | 4.751 | 5.33× |
| rules_js 3.6.1 + Vitest 3.2.6 | 819 | Original toolchain | 0.057 | 4.658 | 82.26× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 819 | Cold | 2.696 | 10.925 | 4.05× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 819 | Warm disk | 0.065 | 5.048 | 77.61× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 819 | Test source edit | 0.081 | 4.557 | 56.61× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 819 | Coreutils version edit | 0.788 | 5.060 | 6.42× |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | 819 | Original toolchain | 0.066 | 4.763 | 71.71× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_js 3.6.1 + Vitest 3.2.6 | Cold | 1072.544 | 3.942 | 101.881 | 2446.686 | 2929.613 |
| rules_js 3.6.1 + Vitest 3.2.6 | Warm disk | 19.529 | 1.887 | 23.513 | 1668.444 | 1635.323 |
| rules_js 3.6.1 + Vitest 3.2.6 | Test source edit | 19.345 | 1.954 | 33.885 | 1652.305 | 1621.962 |
| rules_js 3.6.1 + Vitest 3.2.6 | Coreutils version edit | 842.642 | 2.357 | 32.802 | 1794.522 | 1925.343 |
| rules_js 3.6.1 + Vitest 3.2.6 | Original toolchain | 19.678 | 2.355 | 25.950 | 1820.647 | 1847.862 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Cold | 2579.112 | 3.451 | 103.661 | 2546.264 | 7227.743 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Warm disk | 29.189 | 2.101 | 23.116 | 1767.372 | 2278.132 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Test source edit | 34.147 | 2.665 | 36.560 | 1651.247 | 1967.500 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Coreutils version edit | 751.573 | 1.834 | 27.305 | 2111.018 | 1927.680 |
| rules_js 3.6.1 + Vitest 3.2.6 + Node SDK | Original toolchain | 33.627 | 2.079 | 23.350 | 1725.558 | 2094.957 |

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
- npm_translate_lock and npm_link_all_packages generate the Vitest graph.
  The 819 products include 52 package trees containing 722 files, 79 relative
  links, eight launchers, eight test files, an entry point and a js_library
  source. Runfiles trees and manifests are excluded. Bazel downloads all
  intermediate outputs on disk hits so the same products can be compared.
  Fazel restores 149 actions warm and 148 after one test file changes.
  Switching coreutils to 0.1.0 invalidates analysis and ten copies. Returning
  to 0.5.0 must reuse the original analysis and all 149 actions.
- Each round starts with empty action and repository caches. The warm and
  edit builds reuse these caches. Tool order alternates across rounds.
  Timings exclude workspace setup, output comparison and test execution.

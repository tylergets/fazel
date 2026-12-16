# License reports with rules_license and Bazel 9

2026-12-16 13:52 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds a license inventory and its checksum from the sources pinned in [flake.lock](../flake.lock).
Both tools use the [same graph](../integration/providers_test.go) and unmodified rules_license 1.0.0. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_license 1.0.0 | 2 | Cold | 0.869071 | 4.932784 | 5.68× |
| rules_license 1.0.0 | 2 | Same checkout | 0.021555 | 6.608426 | 306.59× |
| rules_license 1.0.0 | 2 | Fresh checkout, disk | 0.015498 | 4.608340 | 297.34× |
| rules_license 1.0.0 | 2 | Fresh worker, HTTP | 0.024269 | 5.074416 | 209.09× |
| rules_license 1.0.0 | 2 | Metadata edit | 1.224094 | 5.367005 | 4.38× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_license 1.0.0 | Cold | 835.019 | 0.045 | 18.957 | 1448.969 | 2557.026 |
| rules_license 1.0.0 | Same checkout | 10.543 | 0.081 | 5.465 | 2187.781 | 2849.451 |
| rules_license 1.0.0 | Fresh checkout, disk | 7.084 | 0.052 | 4.806 | 1418.787 | 2088.792 |
| rules_license 1.0.0 | Fresh worker, HTTP | 13.377 | 0.060 | 8.254 | 1499.132 | 2470.920 |
| rules_license 1.0.0 | Metadata edit | 1154.744 | 0.075 | 34.896 | 1589.754 | 2775.232 |

## Targets

- rules_license 1.0.0: `//:digest`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --licenses 3`. The upstream
  licenses_used macro and gather_licenses_info aspect collect 4,095 MIT
  notices from overlapping filegroup closures. Two more targets reuse
  notices, one via a package default. A third opts out.
- Compare the complete JSON and its SHA-256 file after every build.
  Bazel writes JSON internally and caches the checksum action on disk
  or HTTP. Fazel caches both. Changing a nested BUILD file to select a
  different license requires reanalysis and changes both outputs.
- Eight jobs, offline inputs and alternating tool order. Bazel 9.3.3 runs
  in batch mode with installation extraction excluded. The HTTP workers
  start with empty local caches. Checkout and comparison are untimed.

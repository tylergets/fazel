# Reanalyzing a large toolchain hub

[`BenchmarkMultitoolRegistrations`](../integration/registry_test.go) uses
`rules_multitool` 1.11.1 to generate 256 toolchain types and their Linux
x86-64 implementations. A single `:all` pattern registers the hub. Each
entry points to the same pinned GNU diffutils 3.12 `cmp` binary so the
benchmark measures catalog size rather than download volume.

Each Fazel binary primes its own checkout and disk cache. A new BUILD
comment forces reanalysis on every timed build. The benchmark alternates
binary order, restores all 256 actions and compares the tool links against
Bazel 9.3.3 by path, destination within the repository, executable bits
and SHA-256. Setup, edits, the Bazel reference build and product comparisons
are outside the timed interval.

## Indexing wildcard registrations

| Fazel | Wall (ms) | Analysis (ms) | Inputs (ms) | Execution (ms) |
| --- | ---: | ---: | ---: | ---: |
| `dd21c1e` | 1506.6 | 1478.0 | 13.432 | 2.795 |
| `9d9e418` | 1025.1 | 997.5 | 11.507 | 2.799 |

Medians of 11 pairs on a shared Ryzen 9 7940HS with eight jobs. Other
checks ran concurrently. The indexed version finished faster in 8 pairs.
Both versions evaluated 516 BUILD files and matched all 256 Bazel products
in each build. Fazel now sorts the package's registrations once per
configuration and remembers which types it has already seen. It stops
at the first compatible match, preserving registration priority.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/dd21c1e/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkMultitoolRegistrations$' -benchtime=11x -count=1 -v ./integration
```

## Avoiding temporary repository trees

| Fazel | Wall (ms) | Analysis (ms) | Inputs (ms) | Execution (ms) |
| --- | ---: | ---: | ---: | ---: |
| `6c2e915` | 1217.6 | 1172.8 | 14.853 | 3.059 |
| `2014c59` | 374.8 | 355.3 | 9.473 | 2.057 |

In a separate 11-pair run, buffering nested templates and SHA-256-pinned
downloads cut wall time in every pair. Both builds matched all 256 tools
in every round. Fazel verifies the download before returning to the rule.
If a command needs a private copy, Fazel checks the bytes again when
staging it. The same check applies when publishing a new tool tree.

The two runs shared the host with other checks. Compare the rows within
each table. To reproduce the second run, use the command above with a
`6c2e915` baseline and a `2014c59` checkout.

## Recursive registrations

`BenchmarkMultitoolRecursive` replaces `@project_tools//toolchains:all`
with `@project_tools//...`. The hub's generated BUILD paths are fixed for
one analysis request. Fazel now finds and sorts them once, then reuses
that list for each toolchain type and configuration.

| Fazel | Wall (ms) | Analysis (ms) | Inputs (ms) | Execution (ms) |
| --- | ---: | ---: | ---: | ---: |
| `2ae3020` | 406.1 | 385.4 | 7.927 | 1.948 |
| `d517cf9` | 245.3 | 232.9 | 4.195 | 1.096 |

These are medians across 11 alternating pairs. Load varied considerably
during concurrent Nix checks. Comparing within pairs, the new version
finished faster in 9 of 11, with a median wall-time reduction of 20.1%.
All 22 builds evaluated 517 BUILD files, restored 256 actions, executed
none and matched all 256 Bazel 9.3.3 products.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/2ae3020/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkMultitoolRecursive$' -benchtime=11x -count=1 -v ./integration
```

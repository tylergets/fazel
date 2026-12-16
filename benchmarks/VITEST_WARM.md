# Rebuilding eight Vitest targets in place

Fazel used to unpack every tree smaller than 1 MiB on each cache hit.
That rewrote hundreds of npm files even when no sources had changed.
The same Linux verification used for large SDK trees now covers small
packages. It checks the cached record and the complete set of published
paths, modes and file identities. A changed or extra member forces a restore.

| Build | Wall (ms) | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `652e18e` | 70.08 | 6.149 | 0.154 | 56.86 |
| Verify small trees | 18.72 | 7.818 | 0.155 | 4.845 |

Each column is a separate median across 15 alternating pairs on a shared
Linux host. Both binaries used eight jobs, independent workspaces and
local caches. Each ran twice before timing. The candidate finished faster
in all 15 pairs, with a median within-pair reduction of 75.8%. Wall times
ranged from 54.82–141.15 ms before and 11.50–43.69 ms after.

All 30 timed builds restored 149 actions, executed none and evaluated no
BUILD files. After each build the harness compared 819 products with
Bazel 9.3.3, including npm tree contents and relative link destinations.
The measurement covers `build`, excluding test execution and the comparison.
See the [fresh checkout benchmark](VITEST_BENCHMARKS.md) for a different
cache state.

```sh
FAZEL_BENCHMARK_BASELINE=/absolute/path/to/652e18e/fazel nix develop -c go test \
  -run '^$' -bench '^BenchmarkVitestWarm$' -benchtime=15x -count=1 -v ./integration
```

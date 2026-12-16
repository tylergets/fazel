# Fazel vs. Bazel

See [upstream results](UPSTREAM_BENCHMARKS.md) for C, C++ and Starlark generators.

## Compatibility suite

These small-suite measurements predate shared execution trees (commit `05921cf`).

Measured 2026-12-14 04:42 UTC. Wall-clock milliseconds, 20 runs per tool per scenario.
The ratio is Bazel's median divided by Fazel's median.

| Scenario | Fazel p50 | Fazel p95 | Bazel p50 | Bazel p95 | Median ratio |
| --- | ---: | ---: | ---: | ---: | ---: |
| Fresh worktree, cold | 322.54 | 340.38 | 2220.01 | 2260.26 | 6.9× |
| Fresh worktree, warm disk | 14.19 | 16.45 | 1879.66 | 1930.29 | 132.5× |
| Fresh worktree, warm HTTP | 33.27 | 40.59 | 2045.10 | 2109.58 | 61.5× |
| Same worktree, no changes | 17.31 | 19.03 | 81.53 | 122.80 | 4.7× |

Both tools build the same 20 targets across 16 fixtures, including the Python todo CLI,
JavaScript expense reporter, Ruby site generator, translation compiler, ZIP packager
and a two-department catalog. Every timed build must match
the reference Bazel build's 225 regular files by path, executable bits and exact bytes.
The harness also checks the reported execution or cache hits for each scenario.

## Method

- Fresh worktrees use separate Git checkouts at one commit. Bazel runs in batch
  mode with a new JVM and output base. The small suite reuses an extracted
  installation. The large cold run includes extraction. JVM startup and analysis
  can dominate the small suite.
- Cold starts with empty build caches. Warm disk reuses Bazel's disk action cache
  and Fazel's local analysis and action caches, primed in other worktrees.
- Warm HTTP starts with empty local caches. Each tool uses its own protocol over
  loopback with disk-backed storage. All outputs are downloaded. This measures
  local HTTP overhead, not a network deployment.
- The unchanged rebuild reuses the same checkout and existing outputs.
  Bazel keeps its server running; Fazel starts a fresh process.
- Timing spans CLI launch to exit. Tool order alternates each round in the small suite.
  The large catalog runs Bazel first and reuses each cold build's cache once. Compilation
  of Fazel, Git setup, cache priming and artifact checks are excluded. OS page
  caches are not flushed. p95 uses the nearest rank.

## Environment

- AMD Ryzen 9 7940HS w/ Radeon 780M Graphics (linux/amd64, 16 logical CPUs)
- bazel 7.6.0- (@non-git); Fazel built with go1.27.4. Toolchains pinned by [flake.lock](../flake.lock).
- Local genrule execution with the same Nix tool path, Bzlmod disabled.

Regenerate from the repository root:

    ./scripts/benchmark.sh 20

## Large project: 100,001 targets

One sample per cell, in seconds. The [catalog generator](../scripts/generate_catalog.py)
creates 1,000 packages with 99 product CSV rules and one bundle rule each.
The final `//catalog:build` rule combines all 1,000 bundles. All 100,001
genrules are reachable and each produces one file. Every build is checked
against the cold Bazel output, including all intermediate files.

| Fresh worktree | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | ---: | ---: |
| Cold | 26.143 | 104.711 | 4.01× |
| Warm disk | 10.892 | 21.557 | 1.98× |

Measured 2026-12-14 at `8783cee`, with local execution and deferred cleanup.
The earlier `4035ab4` sample with isolated execution took 109.993 s cold and
6.186 s warm for Fazel, versus 89.240 s and 13.561 s for Bazel. Both tools'
warm times varied between runs. These are separate measurements, not a
controlled estimate of the effect of changing the executor.

### Compact genrule graphs

Compared with `a449e60`, the packed genrules in `0c714ed` reduced the
catalog analysis record from 34,987,388 to 2,466,270 bytes. The timed
prototype preceded the final decoder bounds checks. Each client primed
its own disk cache. All 26 builds matched the 100,001 regular files from
Bazel 7.6.0 by relative path, executable bits and SHA-256. Every warm
build restored all actions without evaluating BUILD files.

Eight jobs, alternating client order within each repeated state. Times in
milliseconds, peak RSS in MiB. The first two rows are single samples.

| State | Graph | Wall | Analysis | Inputs | Execution | Peak RSS |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Cold | JSON | 31,565 | 1,526 | 2.27 | 30,002 | 574 |
| Cold | Packed | 37,940 | 1,371 | 2.78 | 36,529 | 413 |
| Same checkout, 9 pairs | JSON | 827 | 297 | 2.31 | 492 | 237 |
| Same checkout, 9 pairs | Packed | 665 | 136 | 3.97 | 498 | 201 |
| Fresh checkout, 3 pairs | JSON | 7,436 | 387 | 2.55 | 7,016 | 234 |
| Fresh checkout, 3 pairs | Packed | 5,297 | 131 | 4.11 | 5,132 | 195 |

Packed graphs reduced analysis time and peak RSS in every pair. Every
warm build also finished sooner, despite slower source input checks in
the same checkout. The cold build took 6.37 s longer overall. Execution
varied substantially on the shared host, especially while creating
100,001 files, so the fresh-checkout wall difference cannot be attributed
to graph loading alone.

To run an equal number of rounds per state, set `FAZEL_BENCHMARK_BASELINE`
to an absolute path to the `a449e60` binary and run:

```sh
nix develop -c go test -run '^$' -bench '^BenchmarkCatalogFootprint$' \
  -benchtime=3x -timeout=30m -count=1 -v ./integration
```

## Execution tree staging

One cold round on 2026-12-14 using the same Fazel binary for all three
configurations. Each build evaluated 1,001 packages, ran 100,001 actions
and had zero cache hits. The script checked all 100,001 regular files by
path, executable bits and SHA-256. This comparison measures Fazel’s
execution strategies separately from the Bazel runs above.

| Execution tree | Cleanup | Staged inputs | Wall time |
| --- | --- | ---: | ---: |
| Private per action | Immediate | 199,000 | 110.386 s |
| Shared per build | Immediate | 1,000 | 23.102 s |
| Shared per build | Deferred | 1,000 | 22.250 s |

Sharing the tree avoided 198,000 input copies. The additional difference
from deferring cleanup was under a second in this round. An earlier
immediate-cleanup pair took 132.599 s isolated and 40.207 s shared.

Run `nix develop -c python3 scripts/benchmark_staging.py --rounds 3` to
rotate the order and report median paired differences.

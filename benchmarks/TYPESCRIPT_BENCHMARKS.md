# TypeScript 7 SDK and eight Vitest targets

## Reproducing a compiler change

Run `./scripts/benchmark.sh --compiler-change 10` on Linux. Set
`FAZEL_BENCHMARK_BASELINE` to the absolute path of another Fazel binary
to alternate between the two. The benchmark primes each binary separately
on TypeScript 7.0.2, then uses a fresh checkout and a hard-linked copy of
its cache for each 5.8.2 trial. It checks the 957 products against Bazel
9.3.3 and requires a graph miss, five executions and 153 hits every time.
The `-ms` metrics are medians. CPU includes child processes; parallel work
can use more CPU time than the elapsed wall time. Only the Fazel commands
are timed.

## Compiler execution under lower load

The 730 ms execution gap in the three-round bytecode comparison below
fell to **13 ms** after the concurrent Nix checks finished. Bytecode reuse
reduced analysis and wall time in all ten pairs. The median within-pair
changes were −79 ms in analysis, +17 ms in execution and −55 ms overall.

| Revision | Wall (ms) | Analysis | Inputs | Execution | Fazel CPU¹ | Child CPU¹ | Allocated¹ (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `6565287` | 1708.351 | 733.986 | 17.883 | 936.496 | 184.389 | 1874.152 | 7.68 |
| `0e32415` | 1634.644 | 653.401 | 17.678 | 949.666 | 184.618 | 1889.869 | 7.71 |

¹ Execution only. These are medians of each metric, so their differences
can differ from the median paired changes. We sampled `getrusage` for the
process and its children and Go memory counters around the scheduler.
Median execution GC counts were 0 and 0.5. The `src/add.js` compiler
command accounted for 821 vs 835 ms. Validation ran concurrently for
216 vs 214 ms. Staging, unpacking and publishing TypeScript took about
37, 23 and 52 ms respectively on both versions.

The profiler alternated order, pinned both processes and their children
to CPUs 0, 2, …, 14 on a Ryzen 9 7940HS and used eight jobs. Median Linux
CPU pressure (`some`) was 1.15% vs 1.20%, compared with 32% vs 36% in two
pairs during the Nix checks. All 20 measured trials matched the same 957
products, evaluated 145 BUILD files, staged 13 inputs, ran five actions and
restored 153. The remaining timing difference tracks the compiler process;
the measurements show similar CPU and allocation costs in Fazel itself.

## Reusing the patched Vite import

With `3bb015e`, switching compilers also reran `tar`, `coreutils` and
`bash` to recreate the unchanged Vite 7.3.8 package. `aa96cd8` rechecks
the patch and tools, then restores the generated files locally. Only two
`yq` calls remained in the repository-command trace. With downloads disabled
and `vite-7.3.8.tgz` removed, the switch succeeded. Editing the patch
required the tarball again and reran just one action once it was available.

| Revision | Wall (ms) | Analysis | Inputs | Execution | Compiler command |
| --- | ---: | ---: | ---: | ---: | ---: |
| `3bb015e` | 1639.117 | 655.618 | 17.750 | 944.102 | 830.498 |
| `aa96cd8` | 1639.732 | 638.096 | 17.709 | 964.158 | 852.989 |

Eight alternating pairs used the same CPU affinity, with separate primed
caches because the repository record format changed. All 16 trials matched
957 products and reused 153 actions. Analysis improved in seven pairs
(median paired change −17 ms), but median wall time was effectively flat.
The compiler command alone varied by more than the analysis saving.

## Warm graph reads for patched Vite

Ten generated files accounted for 2,177,690 bytes before JSON encoding.
`59efe5e` stores their bytes directly after the graph metadata, under the
same checksum. This cut the record from 3,614,379 to 2,889,544 bytes
(20%) and the JSON portion from 3,614,347 to 711,821 bytes (80%).

Medians in milliseconds over 12 alternating rounds on eight cores, after
one cold and one warm build per binary. Every timed build reused all 198
actions. Both final trees matched across 3,539 products. Other builds ran
concurrently, so the wall-time difference includes execution noise.

| Revision | Wall | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `aa96cd8` | 97.425 | 32.302 | 12.200 | 46.034 |
| `59efe5e` | 91.448 | 28.690 | 12.409 | 43.162 |

## Compiler-change analysis profile

The three-round tree-capture comparison below showed analysis increasing
from 998 to 1,539 ms after switching compilers. In a follow-up with seven
alternating rounds, the gap narrowed to 103 ms. The two revisions each
used 1.56 seconds of sampled analysis CPU in a separate profiled run.
Their code differs only in execution and output storage. The timing gap
varied with machine load; these runs don't establish a regression caused
by capture.

For each trial we copied a primed 7.0.2 cache using hard links, made a
fresh checkout and changed `ts-version.json` to 5.8.2. All 28 trials
recorded 145 BUILD evaluations, ran five actions, reused 153 and produced
the same 957 products. Medians in milliseconds, eight jobs, Linux x86-64:

| Revision | Wall | Analysis | Inputs | Execution |
| --- | ---: | ---: | ---: | ---: |
| `0537bdb` (before streaming capture) | 1936.867 | 842.206 | 17.764 | 1071.724 |
| `ba1939f` (streaming capture) | 2527.094 | 945.361 | 18.669 | 1566.392 |
| `d1d436f` (before bytecode reuse) | 2358.276 | 917.104 | 20.543 | 1322.340 |
| Local bytecode reuse prototype | 2093.204 | 863.779 | 18.291 | 1140.330 |

We profiled `analyze` separately with Go's CPU and allocation profilers.
`compileStarlark` accounted for 240 ms of 1,500 ms sampled CPU on
`d1d436f`. The prototype reused compiled `.bzl` files of at least 16 KiB
from a local cache. Compilation fell to 130 ms of 1,410 ms sampled CPU,
and allocations attributed to `loader.program`, including decoding,
fell from 77 to 44 MiB. These are single-run samples, not peak RSS.
[`0e32415`](https://github.com/tylergets/fazel/commit/0e32415) also
streams writes of newly compiled bytecode to the local cache.

## Local bytecode reuse

Three full rounds with `0e32415`, its parent `6565287` and Bazel 9.3.3.
The compiler-change analysis median fell **9.8%**, from 1,425 to 1,286 ms.
The build as a whole took longer: execution rose from 1,989 to 2,719 ms.
Other builds ran concurrently, and baseline wall times for that change
ranged from 1.869 to 3.582 seconds. The cache only helps on reanalysis.
Cold builds populate it, and graph hits skip Starlark compilation entirely.

Medians on a Ryzen 9 7940HS with eight jobs. Stage times are milliseconds.

| State | Tool | Wall (s) | RSS (MiB) | Analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | Bazel | 20.104 | 945.598 | — | — | — | 4213.061 | 12231.686 |
| Cold | Fazel | 8.609 | 119.984 | 5331.328 | 105.390 | 3168.987 | — | — |
| Cold | Baseline | 10.846 | 118.539 | 7594.634 | 107.169 | 3376.335 | — | — |
| Same workspace | Bazel | 6.077 | 778.031 | — | — | — | 1920.080 | 2922.156 |
| Same workspace | Fazel | 0.172 | 35.246 | 58.096 | 21.272 | 88.201 | — | — |
| Same workspace | Baseline | 0.171 | 33.309 | 50.529 | 22.383 | 84.359 | — | — |
| Fresh workspace | Bazel | 10.153 | 1093.141 | — | — | — | 3259.003 | 4883.181 |
| Fresh workspace | Fazel | 0.346 | 33.953 | 52.463 | 22.434 | 258.355 | — | — |
| Fresh workspace | Baseline | 0.339 | 34.934 | 50.919 | 27.582 | 237.225 | — | — |
| Source edit | Bazel | 7.853 | 873.547 | — | — | — | 2489.560 | 3843.288 |
| Source edit | Fazel | 1.625 | 90.289 | 53.644 | 23.767 | 1546.518 | — | — |
| Source edit | Baseline | 1.623 | 91.039 | 50.693 | 22.766 | 1541.597 | — | — |
| Compiler change | Bazel | 10.740 | 918.398 | — | — | — | 3003.761 | 5945.917 |
| Compiler change | Fazel | 3.969 | 257.660 | 1286.264 | 28.534 | 2719.476 | — | — |
| Compiler change | Baseline | 3.558 | 256.262 | 1425.449 | 24.681 | 1989.440 | — | — |

## Streaming tree capture

[`ba1939f`](https://github.com/tylergets/fazel/commit/ba1939f) streams
large directory outputs to the cache while creating the checkout copy.
The baseline is its parent, [`0537bdb`](https://github.com/tylergets/fazel/commit/0537bdb).
Cold peak RSS fell **67%**, from 411 to 135 MiB. Across all three rounds
the new binary used 121–136 MiB cold, compared with 366–447 MiB before.

Medians over three rounds on a Ryzen 9 7940HS, Linux x86-64, eight jobs.
Wall times are in seconds, stage times in milliseconds. Other Nix checks
ran concurrently. Cold wall time ranged from 5.148 to 9.584 s on the
baseline alone. The compiler change took longer, with most of the increase
in analysis. Treat small latency differences as inconclusive.

| State | Tool | Wall (s) | RSS (MiB) | Analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | Bazel | 15.030 | 915.129 | — | — | — | 4479.011 | 10131.428 |
| Cold | Fazel | 6.680 | 135.254 | 4526.541 | 77.073 | 2065.330 | — | — |
| Cold | Baseline | 7.156 | 411.426 | 4089.346 | 77.066 | 2940.569 | — | — |
| Same workspace | Bazel | 7.058 | 848.594 | — | — | — | 2781.241 | 2922.665 |
| Same workspace | Fazel | 0.102 | 32.895 | 35.614 | 15.018 | 47.445 | — | — |
| Same workspace | Baseline | 0.135 | 37.875 | 43.126 | 13.769 | 70.269 | — | — |
| Fresh workspace | Bazel | 6.890 | 866.312 | — | — | — | 2395.442 | 3478.761 |
| Fresh workspace | Fazel | 0.256 | 33.586 | 34.493 | 13.357 | 198.839 | — | — |
| Fresh workspace | Baseline | 0.321 | 38.375 | 54.389 | 23.159 | 232.628 | — | — |
| Source edit | Bazel | 9.739 | 877.227 | — | — | — | 2970.692 | 4021.598 |
| Source edit | Fazel | 1.672 | 89.414 | 38.801 | 15.623 | 1567.158 | — | — |
| Source edit | Baseline | 1.679 | 94.664 | 51.579 | 21.291 | 1594.067 | — | — |
| Compiler change | Bazel | 10.360 | 795.102 | — | — | — | 2783.058 | 5230.716 |
| Compiler change | Fazel | 3.123 | 253.227 | 1538.784 | 21.011 | 1426.946 | — | — |
| Compiler change | Baseline | 2.847 | 254.531 | 997.696 | 20.491 | 1483.677 | — | — |

## Streaming tree restore

Medians over 3 rounds, Linux x86-64, eight jobs. RSS is the peak reported
by Linux for each command. Stages are in milliseconds; separate medians
exclude some process overhead and need not sum to wall time.

| State | Tool | Wall (s) | RSS (MiB) | Analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | Bazel | 10.089 | 1018.402 | — | — | — | 2596.921 | 6816.569 |
| Cold | Fazel | 4.272 | 441.539 | 2773.241 | 62.930 | 1371.930 | — | — |
| Cold | Baseline | 4.332 | 363.516 | 2733.049 | 66.506 | 1418.934 | — | — |
| Same workspace | Bazel | 4.173 | 774.129 | — | — | — | 1531.373 | 1783.113 |
| Same workspace | Fazel | 0.082 | 32.391 | 32.115 | 11.612 | 32.363 | — | — |
| Same workspace | Baseline | 0.374 | 584.387 | 32.346 | 12.318 | 248.784 | — | — |
| Fresh workspace | Bazel | 5.159 | 1077.441 | — | — | — | 1652.974 | 2606.195 |
| Fresh workspace | Fazel | 0.189 | 33.734 | 32.156 | 11.768 | 138.823 | — | — |
| Fresh workspace | Baseline | 0.305 | 583.449 | 31.231 | 11.698 | 167.001 | — | — |
| Source edit | Bazel | 4.382 | 784.809 | — | — | — | 1483.008 | 2072.149 |
| Source edit | Fazel | 0.974 | 92.914 | 32.748 | 11.772 | 922.576 | — | — |
| Source edit | Baseline | 1.119 | 586.117 | 32.210 | 12.691 | 1001.164 | — | — |
| Compiler change | Bazel | 5.764 | 903.883 | — | — | — | 1935.835 | 2879.213 |
| Compiler change | Fazel | 1.802 | 256.152 | 703.820 | 17.213 | 1061.539 | — | — |
| Compiler change | Baseline | 1.796 | 260.688 | 700.546 | 17.671 | 1058.059 | — | — |

Baseline is [`ee25c47`](https://github.com/tylergets/fazel/commit/ee25c47).
Fazel uses that revision with streaming tree restoration and Linux output
reuse. Both ran on the same Ryzen 9 7940HS. Run `./scripts/benchmark.sh
--typescript 3` with `FAZEL_BENCHMARK_BASELINE` set to an absolute path to
the earlier Fazel binary to include the baseline rows.

## Method for the full SDK comparisons

The [fixture](../integration/upstream_test.go) uses the TypeScript 7.0.2 SDK,
upstream ts_project, patched Vite and eight linked Vitest targets. Each tool
starts with empty repository and action caches and a populated Nix distdir.
Bazel 9.3.3 runs in batch mode with its installation pre-extracted. Tool
order reverses each round. The second build reuses the workspace; the third
uses a new checkout with the same disk caches. The fourth changes addition
to subtraction in that checkout. Fazel runs 198 actions cold, restores all
198 on both warm builds and reruns the source copy and compiler on the edit.

The final build changes only the watched compiler version to 5.8.2 in
another fresh checkout, invalidating analysis and reusing 153 of 158 actions.
Each round compares 3,539 products per TypeScript 7 build and 957 for 5.8.2
across target and execution configurations by relative path, type, executable
bits, file digest and symlink destination. Timing excludes setup, comparison
and test execution.

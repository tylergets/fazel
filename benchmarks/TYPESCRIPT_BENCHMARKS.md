# TypeScript 7 SDK and eight Vitest targets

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

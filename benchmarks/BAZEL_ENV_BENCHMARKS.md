# Upstream bazel_env and Node SDK

`bazel_env.bzl` 0.11.1 builds a developer environment with a formatter,
the `$(NODE_PATH)` launcher, a Node SDK directory link and upstream
`chmod` and `sha256sum` toolchains. The [fixture](../integration/transitions_test.go)
also checks toolchain selection and the relative SDK link from a genrule.
The environment's local `no-cache` action needs a private copy of the
124,902,584-byte Node 22.23.4 executable on every Fazel build.

## Copy-on-write staging

Linux x86-64, Ryzen 9 7940HS, Btrfs, eight jobs, Nix dev shell. Times in
milliseconds. Each tool starts with a separate empty cache. Cold is one
observation per tool; the other rows are medians of four rounds, reversing
tool order between rounds. Some early samples overlapped integration tests.

| State | Fazel `ef20ef5` | Fazel `b8dc8cd` | Bazel 9.3.3 batch |
| --- | ---: | ---: | ---: |
| Cold | 3,283 | 3,124 | 9,557 |
| Same checkout | 150.0 | 47.69 | 3,918 |
| Fresh checkout, warm disk | 154.2 | 47.08 | 3,953 |
| Source edit | 149.3 | 46.32 | 3,802 |
| Fresh checkout, empty disk, loopback HTTP | 1,600 | 1,511 | — |

| State | Analysis | Inputs | Execution | Prior execution | Bazel init | Bazel analysis + build |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | 2,772 | 121.3 | 119.8 | 135.5 | 1,514 | 6,417 |
| Same checkout | 29.59 | 0.258 | 10.48 | 110.6 | 1,264 | 1,901 |
| Fresh checkout | 29.95 | 0.569 | 9.861 | 110.8 | 1,156 | 1,963 |
| Source edit | 29.01 | 0.249 | 10.39 | 109.0 | 1,243 | 1,835 |
| Empty disk, HTTP | 1,401 | 86.28 | 15.20 | 115.8 | — | — |

All 47 builds matched the same 17 products across five configurations,
including executable bits and exact relative symlink targets. The edit
changes the formatter's data file to a new value in each fresh checkout.
The two Fazel versions each executed 15 cold actions, restored 14 on
unchanged builds and restored 13 after edits. All non-cold Fazel builds
evaluated zero BUILD files. Empty-disk workers still unpack the pinned
Node distribution from the offline distdir during analysis.

The [benchmark](../integration/bazel_env_test.go) measures command wall time
including immediate Fazel cleanup, excluding checkout creation, edits,
profile parsing and product checks. The Bazel runs use a disk cache,
download all outputs and remove the `dev_all_tools` stamp on repeat
builds as the upstream launcher does. Bazel's profile combines analysis
and execution. Stage medians exclude some process overhead and do not
sum to wall time. The separate integration test also installs and runs
the tools after cleanup.

## Reproduce

```sh
./scripts/benchmark.sh --bazel-env 4
```

To compare two versions, set `FAZEL_BENCHMARK_BASELINE` to the absolute
path of a second Fazel binary built in the same Nix shell. Use a filesystem
supporting Linux `FICLONE` for the execution tree and the repository cache.
On other filesystems, Fazel streams and hashes the staged bytes.

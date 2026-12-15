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

## Shared glob results

The SDK's `bin/nodejs/**` glob appeared four times in the same analysis
graph because several configurations loaded the same BUILD file. `8e2d8d9`
walks it once and keeps one validation record. A second four-round comparison
used `b8dc8cd` as its own baseline. All 47 builds again matched 17 products.
Times below are milliseconds, with the same sampling protocol as above.

| State | Prior wall | New wall | Analysis before → after | Inputs | Execution | Bazel wall | Bazel init | Bazel analysis + build |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | 2,175 | 2,111 | 2,055 → 1,981 | 94.94 | 17.91 | 8,566 | 1,163 | 5,816 |
| Same checkout | 50.19 | 33.31 | 29.69 → 13.08 | 0.214 | 12.71 | 3,544 | 1,125 | 1,689 |
| Fresh checkout | 50.51 | 34.89 | 30.10 → 13.32 | 0.706 | 12.74 | 3,769 | 1,073 | 1,863 |
| Source edit | 49.04 | 33.62 | 29.23 → 13.52 | 0.320 | 11.60 | 3,644 | 1,128 | 1,739 |
| Empty disk, HTTP | 1,458 | 1,446 | 1,347 → 1,337 | 88.16 | 13.83 | — | — | — |

The new binary was faster in every same-checkout, fresh-checkout and edit
pair. Empty-disk workers still spend most of their time extracting the SDK.
The pinned Node archive has one XZ block, expanding from 29.6 to 192.4 MiB.
In three separate probes, reading the compressed file to `/dev/null` took
2.3 ms at the median. XZ 5.8.4 took 1,105 ms to decompress it to `/dev/null`
without parsing tar headers or writing any SDK files. These probes overlapped
integration tests; their times are separate from the build measurements.

```sh
nix develop -c bash -c '
  archive="$BAZEL_DISTDIR/node-v22.23.4-linux-x64.tar.xz"
  xz --list --verbose "$archive"
  for i in 1 2 3; do
    time cat "$archive" >/dev/null
    time xz --decompress --stdout --format=xz --memlimit-decompress=256MiB "$archive" >/dev/null
  done
'
```

## Verified XZ snapshots

`4513ca4` compresses the original tar stream with Zstandard while it
extracts large XZ archives. Fazel publishes a snapshot only after extraction
succeeds and the source digest matches. The analysis graph carries the
snapshot's SHA-256. Both encodings use the same tar reader and replay the
same repository recipe. A warm repository needs neither archive.

Against `9ad5d99`, the first four-round run reduced median empty-worker
wall time from 1,478 to 742 ms and analysis from 1,369 to 634 ms. The
single cold observations were 2,115 and 2,282 ms respectively. Some
samples overlapped integration tests. All 47 builds matched 17 products.

The loopback cache served 61,501,142 response body bytes per new worker,
up from 215,125. The snapshot record accounts for 61,285,940 bytes.
The baseline read the 31,029,996-byte XZ archive from the Nix distdir,
outside the HTTP byte count. On a slower network the extra transfer can
outweigh the decompression savings. The integration test also removes
the XZ distribution on the new worker, disables repository downloads
and checks the installed runtime, npm, npx and corepack links against Bazel.

### Overlapping input hashing

The Node executable is the third of 5,866 tar entries. `ab2cc99` starts
hashing the executable as soon as it is written, while the decoder and tar
reader process the remaining 77 MB. It reuses the digest only if the
archive verifies and the file still matches its local identity stamp.
Patches or replacements that change this stamp require another read.

The second four-round comparison measures both changes against `9ad5d99`.
Times are milliseconds; cold is one observation per binary. All 47 builds
again matched 17 products. Each empty-disk build restored 14 actions,
executed one and evaluated zero BUILD files.

| State | Prior wall | New wall | Analysis before → after | Inputs before → after | New execution | Bazel 9.3.3 batch wall |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | 2,105 | 2,095 | 1,986 → 2,057 | 82.12 → 7.85 | 15.08 | 8,665 |
| Same checkout | 34.19 | 34.91 | 12.90 → 13.94 | 0.32 → 0.26 | 13.44 | 3,508 |
| Fresh checkout | 33.96 | 33.35 | 14.61 → 13.68 | 0.57 → 0.65 | 11.96 | 3,665 |
| Source edit | 35.05 | 31.42 | 14.88 → 13.49 | 0.28 → 0.33 | 12.37 | 3,507 |
| Empty disk, HTTP | 1,449 | 622.3 | 1,343 → 594.2 | 88.11 → 6.29 | 14.41 | — |

Empty-disk wall time fell 57% at the median, with a win in all four pairs.
Linux `ru_maxrss` for the command fell from 65.82 to 19.29 MiB on those
workers. HTTP body sizes were identical to the first comparison. The cold
input savings offset the additional analysis cost in this sample. Warm
and fresh disk times were within a millisecond of the baseline.

## Reproduce

```sh
./scripts/benchmark.sh --bazel-env 4
```

To compare two versions, set `FAZEL_BENCHMARK_BASELINE` to the absolute
path of a second Fazel binary built in the same Nix shell. Use a filesystem
supporting Linux `FICLONE` for the execution tree and the repository cache.
On other filesystems, Fazel streams and hashes the staged bytes.

```sh
tmp=$(mktemp -d)
git archive 9ad5d99 | tar -x -C "$tmp"
nix develop -c go build -C "$tmp" -o "$tmp/baseline" ./cmd/fazel
FAZEL_BENCHMARK_BASELINE="$tmp/baseline" ./scripts/benchmark.sh --bazel-env 4
```

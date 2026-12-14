# Fresh workers with a shared HTTP cache

Fazel now skips pinned archives used only during analysis. In ten alternating
pairs, this reduced median wall time by 82% for Brotli packaging and 48% for
eight Vitest targets. Both builds finished faster in every pair.

| Workload | Revision | Wall (ms) | Analysis | Inputs | Execution |
| --- | --- | ---: | ---: | ---: | ---: |
| Brotli source archive | `d0c81d8` | 119.0 | 101.1 | 4.947 | 6.814 |
| Brotli source archive | `800c9ee` | 21.66 | 7.430 | 4.071 | 6.804 |
| Vitest 3.2.6 | `d0c81d8` | 355.7 | 293.5 | 4.690 | 58.50 |
| Vitest 3.2.6 | `800c9ee` | 186.4 | 122.2 | 4.137 | 54.61 |

Each trial used eight jobs, an empty local cache and a new checkout on a
Ryzen 9 7940HS running Linux. Both binaries had a populated Nix distdir
and independently primed loopback HTTP servers. Timings include the CLI,
HTTP transfers and output publication. Setup and comparisons are excluded.
Stage medians are in milliseconds and need not sum to wall time.

All 40 builds evaluated zero BUILD files and ran zero actions. Each restored
three actions for packaging or 149 for Vitest. The [benchmark](../integration/fresh_worker_test.go)
compares the three or 819 products against Bazel 9.3.3 by relative path,
type, executable bits, content digest and symlink destination.

In a separate [offline check](../integration/tar_test.go), the worker's
distdir contained only `tar_linux_amd64`. It restored the package and then
rebuilt just the archive after a release notes edit. The
[registry test](../integration/registry_test.go) replaces a rule archive's
pin without changing the root module and checks that the new rule runs.

Run `./scripts/benchmark.sh --fresh-worker 10`. To compare two revisions,
set `FAZEL_BENCHMARK_BASELINE` to the absolute path of the other binary.

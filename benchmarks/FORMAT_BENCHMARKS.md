# Go, Python and Terraform formatting

Medians over 3 rounds, eight jobs. Wall time includes running all three
formatters. Build stages exclude the formatter processes and startup.
Other Nix checks were running on the same machine during this sample.

| State | Fazel (s) | Bazel (s) | Fazel analysis (ms) | Inputs (ms) | Execution (ms) | Bazel init + patterns (ms) | Bazel load + build (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Cold | 5.528 | 16.522 | 5340.969 | 215.529 | 2.681 | 6696.472 | 6434.079 |
| Same workspace | 0.168 | 6.571 | 30.653 | 0.310 | 0.188 | 2736.419 | 1833.722 |
| Fresh workspace | 0.122 | 9.689 | 24.809 | 0.217 | 0.496 | 3662.684 | 3737.398 |
| Source edit | 0.175 | 8.129 | 33.615 | 0.238 | 0.190 | 3168.922 | 2975.304 |

The [pnpm workspace](../integration/registry_test.go) runs gofumpt 0.12.0,
Ruff 0.17.6 and OpenTofu 1.11.6 via rules_shell, rules_multitool and rules_tf.
Both tools use Nix's offline distdir. Bazel 9.3.3 runs in batch mode with
a pre-extracted installation and an extra hash for offline manifest lookup.
Fazel uses Bazel 9 names and the upstream OpenTofu checksum lookup.

Each round starts with empty per-tool disk caches. The second run resets
the inputs in place. The third starts in a new checkout with the same
caches. The fourth changes the Go return value and resets the other inputs.
Fazel must restore all three build actions and skip BUILD evaluation after
the cold run. Every run compares the formatted files and build products by
relative path, type, executable bits, SHA-256 and symlink target, excluding
runfiles and manifests. Absolute links are relative to their workspace,
output or external repository root. Tool order alternates; setup and
checks are untimed.

    ./scripts/benchmark.sh --format 3

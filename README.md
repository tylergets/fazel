# Fazel

Fazel is an experimental Go build tool for Bazel `BUILD` files. It shares
analysis and outputs across Git worktrees. Build a target in one checkout, switch to another,
and Fazel can restore the outputs without evaluating a `BUILD` file or running a
shell command. No build daemon needs to stay alive.

Fazel currently supports a [subset of Bazel](#bazel-compatibility) on x86-64 Linux.
The focus is the first build in a fresh worktree.

## Try it

You'll need Git and Nix with flakes enabled. This example builds the
[Python todo app](integration/testdata/todo) in two clean copies of the same
workspace. Both use a new shared cache so you can see exactly what gets reused.

```sh
git clone https://github.com/tylergets/fazel.git
cd fazel
nix build

fazel="$PWD/result/bin/fazel"
demo=$(mktemp -d)
for checkout in first second; do
  cp -R integration/testdata "$demo/$checkout"
  (cd "$demo/$checkout" && "$fazel" build --cache-dir "$demo/cache" --stats //todo:build)
done
cat "$demo/second/fazel-bin/todo/tasks.txt"
```

The first build assembles the CLI and runs it to create a task list. The second
restores both files from the cache:

```json
{"analysis_hit":true,"build_evaluations":0,"executed_actions":0,"action_hits":2}
```

In your own workspace, run `fazel build //package:target` from the workspace
root. Outputs go under `fazel-bin/`. By default, all your worktrees share
`$XDG_CACHE_HOME/fazel` (normally `~/.cache/fazel`).

## Performance

On a generated [100,001-target catalog](scripts/generate_catalog.py), Bazel
finished the cold build first. In a fresh worktree with a warm disk cache,
Fazel restored the same files in less than half the time.

| Fresh worktree | Fazel | Bazel 7.6.0 |
| --- | ---: | ---: |
| Cold | 109.99 s | 89.24 s |
| Warm disk cache | 6.19 s | 13.56 s |

These are single runs on an AMD Ryzen 9 7940HS. Each build produced 99,000
product records, 1,000 department bundles and one combined CSV. The benchmark
compared every file, including intermediates. Bazel ran in batch mode with a
new JVM and output base for each worktree.

[Full benchmark results](BENCHMARKS.md) include 20-run medians and p95s for
the smaller suite, a loopback HTTP cache, and an unchanged rebuild with Bazel's
server already running.

## Bazel compatibility

Fazel evaluates Starlark in `BUILD.bazel` and `BUILD` files. For example:

```python
filegroup(name = "chapters", srcs = ["intro.txt", "usage.txt"])

genrule(
    name = "manual",
    srcs = [":chapters"],
    outs = ["manual.txt"],
    cmd = "cat $(SRCS) > $@",
)
```

With this file in `docs/BUILD`, `fazel build //docs:manual` writes
`fazel-bin/docs/manual.txt`.

| Supported | Outside the current subset |
| --- | --- |
| Main-repository labels and explicit `srcs` | External repositories, Bzlmod and `glob` |
| `filegroup` and single-output `genrule` | `.bzl` loads, custom rules and language rulesets |
| Public and private visibility | Package groups |
| `$@`, `$<`, `$(SRCS)` and `$$` | Other Make variables and location expansions |

The [compatibility suite](integration/bazel_test.go) builds 16 fixtures with
both tools in separate Git worktrees. It compares paths, file types, executable
bits and exact bytes. Examples include a [JavaScript expense reporter](integration/testdata/expenses),
[Ruby site generator](integration/testdata/site), [translation compiler](integration/testdata/locales)
and [reproducible ZIP packager](integration/testdata/release).

## How cache reuse works

**Analysis.** Fazel stores the action graph using workspace-relative paths.
For the same target list, it checks the contents of every relevant `BUILD`
file and the package boundaries in the current checkout. An uncommitted change
to a dependency's `BUILD` file can invalidate the graph.

**Execution.** An edit to a source file can reuse analysis. Fazel checks each
action's expanded command, input paths, bytes, executable bits, platform and
tool paths before reusing its output. The Nix package and dev shell set
`FAZEL_TOOL_PATH`. Without it, Fazel uses `PATH` and disables action caching.

**Shared cache.** The optional HTTP server keeps its records on disk, so it can
restart between builds. Clients check local storage first, then the remote
cache, and build locally on a miss. To try it, put `result/bin` on your `PATH`
and start the server in one terminal:

```sh
fazel serve --listen 127.0.0.1:8077 --cache-dir "$HOME/.cache/fazel-shared"
```

In a workspace, publish results from one checkout and read them in another:

```sh
fazel build --remote-cache http://127.0.0.1:8077 --remote-upload //docs:manual
fazel build --remote-cache http://127.0.0.1:8077 --cache-dir "$(mktemp -d)" --stats //docs:manual
```

Use only trusted workspaces, servers and writers. The server speaks Fazel's own
HTTP protocol, accepts unauthenticated writes and can supply commands to run.
Genrules run in temporary directories without an OS sandbox. Cacheable commands
should be deterministic and use only declared inputs and pinned tools.

## Development

```sh
nix flake check                                  # Build and run compatibility checks
nix develop -c go test -count=1 -v ./...          # Run tests with verbose output
./scripts/benchmark.sh 20                         # Regenerate BENCHMARKS.md
```

The regular suite uses a two-department catalog with 201 rules. The benchmark
script runs the smaller suite 20 times per scenario, then the full catalog once
per tool with cold and warm disk caches. To generate the full workspace separately:

```sh
workspace=$(mktemp -d)
nix develop -c python3 scripts/generate_catalog.py "$workspace"
fazel="$PWD/result/bin/fazel"  # built by nix build
(cd "$workspace" && "$fazel" build --stats //catalog:build)
```

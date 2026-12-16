# Fazel

Fazel’s goal is **Bazel compatibility at scale**: build large, unmodified Bazel
projects and produce the same artifacts as Bazel. We check that against real
Bazel builds by comparing output paths, file types, executable bits and bytes.

Fazel is written in Go and prioritizes fast first builds in fresh Git worktrees.
It shares analysis and action results across checkouts through local and remote
caches, without requiring a build daemon.

Today, Fazel implements a [subset of Bazel](#bazel-compatibility) on x86-64
Linux. The benchmarks cover C, C++ and Java compilation, code generation with
upstream Starlark rules, and a 100,001-target catalog.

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
restores both files from the cache. Look for these fields in the second run:

```json
{"analysis_hit":true,"build_evaluations":0,"executed_actions":0,"action_hits":2}
```

In your own workspace, run `fazel build //package:target` from the workspace
root. Outputs go under `fazel-bin/`. By default, all your worktrees share
`$XDG_CACHE_HOME/fazel` (normally `~/.cache/fazel`).

## Build progress

In a terminal, Fazel shows download sizes, repository extraction, input and
action counts, and running tests on stderr. While an action runs, Fazel
shows the rule's `progress_message` or `genrule`'s `message` when provided.
For plain-text updates in CI or a redirected log, use `--progress`:

```sh
fazel run --progress //:format
fazel test --progress --jobs=8 //... 2>progress.log
fazel build --progress --stats //app:cli >stats.json
```

Use `-v` for individual actions, cache hits and timings, `--no-progress`
to hide live updates, or `-q` to hide the summary too. `--stats` alone
writes JSON to stdout with progress disabled.

## Compile an upstream project

The Nix shell provides pinned source trees. Fazel reads the projects’ original
BUILD files and invokes GCC, the archiver and linker directly. The FlatBuffers
example builds `flatc` and runs it through the upstream `flatbuffer_cc_library`
macro to generate C++ from a schema.

```sh
nix develop
go build -o fazel ./cmd/fazel
fazel="$PWD/fazel"
demo=$(mktemp -d)
cp -R "$RE2_SRC" "$demo/re2"
cp -R "$BROTLI_SRC" "$demo/brotli"
cp -R "$DOUBLE_CONVERSION_SRC" "$demo/conversion"
cp -R "$FLATBUFFERS_SRC" "$demo/flatbuffers"
chmod u+w "$demo/re2" "$demo/brotli" "$demo/conversion" "$demo/flatbuffers"
(cd "$demo/re2" && "$fazel" build --stats //:all && "$fazel" test //:re2_test)
(cd "$demo/brotli" && "$fazel" run //:brotli -- --version)
(cd "$demo/conversion" && "$fazel" test --features=-supports_start_end_lib //:cctest)
(cd "$demo/flatbuffers" && "$fazel" build --stats //:monster_test_cc_fbs_srcs)
head "$demo/flatbuffers/fazel-bin/monster_test_generated.h"
```

The [upstream tests](integration/upstream_test.go) check paths, file types,
SHA-256, executable bits and symlink destinations against Bazel 7.6.0 with
`--dynamic_mode=off`, both cold and after restoring from a shared disk cache.
The 30 workloads cover 1,559 products per cache state, including compiler objects.
They compare all 29 root products and 53 objects of
RE2 2022-06-01, plus seven products and 32 objects of Brotli 1.1.0.
Brotli's unrelated `dictionary`
filegroup references an absent file, so both tools build the five C targets
explicitly. The tests run RE2's `re2_test` and compare Brotli compression output.

The [double-conversion 3.3.0 benchmark](benchmarks/CONVERSION_BENCHMARKS.md)
disables `supports_start_end_lib` to make the linker read a static archive.
All 22 objects, `libdouble-conversion.a` and `cctest` match Bazel. The binary
passes all 84 tests. Switching back to the default link reuses all 22 objects.
Editing `cached-powers.cc` reruns one compile, the archive and the link.

The [Bazel 9 benchmark](benchmarks/CONVERSION9_BENCHMARKS.md) uses the same
BUILD file with `rules_cc` 0.2.30. Its Starlark `cc_library` and `cc_test`
implementations select the objects, archive and link inputs. All 24 products
match Bazel 9.3.3 and all 84 tests pass. A fresh HTTP worker can rebuild the
edit without the `rules_cc` archive because coverage is disabled.

Flex 2.6.4 uses the Bazel Central Registry BUILD overlay and source patch.
Nix pins `rules_cc` 0.0.14 in a standalone WORKSPACE for `//:flex_lib`.
The 20 C objects and both libraries match Bazel. This target requests
`no_copts_tokenization` and exports quoted version and M4 definitions.

The `rules_cc` 0.0.14 example `//examples/my_c_archive:main` uses
`cc_common.configure_features` to compile C and create a static archive.
Its Starlark rule merges the archive with a native library through `CcInfo`.
All three objects, the archive and the executable match Bazel. Switching
to `opt` with `--features=-supports_start_end_lib` also checks `libbar.a`,
the standalone `my_c_compile:foo` object and `write_cc_toolchain_cpu` output.
Compiler and archiver paths and digests participate in their respective
action keys. Replacing just `ar` reuses the objects. In `dbg` mode the
example's custom compile embeds the absolute execution directory in DWARF,
so its object, archive and binary differ between Bazel and Fazel.

`TestCCLibraryVariants` reads native `CcInfo` from Starlark and packages
the PIC archive and shared library. In both `fastbuild` and `opt`, six
products match Bazel 7, including the `_solib_k8` symlink. Inspecting the
non-PIC objects and archive in `opt` doesn't cause them to be built.

`TestCCCompilationContext` passes double-conversion's headers through
a Starlark rule to a native C++ client. It checks direct and transitive
headers, virtual include paths and defines against Bazel 7. The client
uses the merged headers without compiling double-conversion's eight
sources or inheriting private defines.

With `rules_cc` 0.2.30, Fazel runs the upstream Starlark feature selection
and variable construction for `//examples/my_c_compile:foo`. `TestModernCC`
compares the object, C++17 command line, platform labels and Make variables
with Bazel 9.3.3 in `fastbuild` and `opt`. The optimized build disables
`random_seed`, enables `treat_warnings_as_errors` and adds a `--cxxopt`.
The action catalog calls upstream `create_fdo_context` in both modes,
comparing all returned fields with Bazel when no profile is selected.
Upstream `cc_helper` classifies sources and headers, expands compiler
options, defines and include paths, and looks up the optional C++ runtime.
That lookup traverses registrations from Java, Kotlin, Rust and Android
without building their SDKs. The fixture checks header ordering,
filegroup versus direct-file extension checks, `config_feature_flag`
defaults and `semantics.get_def_parser()` selection by tag.
The [header fixture](integration/cc9/headers.bzl) builds a diamond with
upstream `create_compilation_context` and `merge_cc_infos`. It compares
direct and transitive headers, include paths, defines and topological
link order. The shared library input appears once, after both dependents.
The [compile fixture](integration/cc9/objects.bzl) uses `cc_common.compile`
with a generated header, transitive headers and both C and C++17 sources.
It checks PIC and non-PIC objects in `opt`. Changing a header used only
by the C++ source rebuilds one of 14 actions in `fastbuild`.
The upstream `//examples/my_c_archive:main` target uses the Starlark
`cc_binary` implementation to link a custom archive with objects from
`cc_library`. Building `:bar` also requests its static and shared libraries.
Changing `linkopts` rebuilds just the shared library and executable. Both
modes compare all products with Bazel 9. The test also requests `main.dwp`
and `main.stripped` separately and runs the stripped binary.
The [action catalog](integration/cc9/cc/private/rules_impl) uses the
upstream delegated implementation and `config.none()` rules to enumerate
the full and filtered toolchain action sets. Its `cpp_compile` execution
group selects GCC and supplies `CC`. A separate `index` group writes the
catalog, including `rules_cc` feature and flag-set providers serialized by
`proto.encode_text`. Changing one action name regenerates only the catalog.

The [rules_cc benchmark](benchmarks/CCAPI_BENCHMARKS.md) runs the archive
example in five cache states. Editing `foo.c` changes only `object.o`,
`archive.a` and `main`. Both tools reuse the other two objects. Medians
over three rounds at `88259ea`:

| Build | Fazel | Batch Bazel 7.6.0 | Fazel actions restored |
| --- | ---: | ---: | ---: |
| Cold | 68.2 ms | 3.585 s | 0 of 5 |
| Same checkout | 4.0 ms | 2.674 s | 5 of 5 |
| Fresh checkout, disk | 4.4 ms | 2.707 s | 5 of 5 |
| Fresh worker, HTTP | 7.2 ms | 2.851 s | 5 of 5 |
| Source edit | 48.7 ms | 2.109 s | 2 of 5 |

The [packaging benchmark](benchmarks/TAR_BENCHMARKS.md) uses `tar.bzl` 0.10.4
and bsdtar to archive Brotli's 92 C sources and headers, release notes and a
generated version file. The archive, mtree manifest and version file match
Bazel 9.3.3 byte for byte. Across three rounds Fazel took 219 ms cold, 21 ms
in a fresh checkout with a warm disk cache and 33 ms after a release notes
edit. Bazel in batch mode took 4.133 s, 3.294 s and 3.357 s.
The [generated-directory test](integration/tar_test.go) also checks that
`tar.bzl` can rebuild its manifest and archive after a tree member changes
on a fresh HTTP worker with only bsdtar in the distdir.

On [fresh HTTP workers](benchmarks/FRESH_WORKER_BENCHMARKS.md), skipping
archives used only during analysis cut median restore time from 119 to 22 ms
for this package and from 356 to 186 ms for eight Vitest targets.

The [JavaScript fixture](integration/js.nix) uses upstream `aspect_rules_js`
2.2.0 with Nix Node.js and coreutils registered through upstream toolchains.
Two `js_test` targets share an entry point, JSON data and a `js_library`.
The check compares seven outputs and runs both launchers with distinct arguments.

A separate run exercises eight Vitest 3.2.6 targets with `aspect_rules_js`
3.6.1, `rules_nodejs` 6.7.7, Protobuf 36.2 and `rules_python` 2.5.2.
Upstream `npm_translate_lock` reads the [pnpm lockfile](integration/vitest/pnpm-lock.yaml),
generated by `pnpm import` 10.34.7 from the [npm lockfile](integration/vitest/package-lock.json).
`npm_link_all_packages()` builds `node_modules` for the tests. Nix supplies
the pinned tarballs offline, including both Linux x64 Rollup binaries because
the default Bazel platform leaves libc unconstrained.
The `rules_nodejs` and `bazel_lib` extensions generate the toolchain
registrations. `bazel_lib` 3.7.0 extracts the official Linux x86-64 uutils
coreutils 0.5.0 release from the offline distdir. The SDK build uses the
official Node.js 22.23.4 archive, including npm, without toolchain overrides.
The test run uses `override_repo` for a Nix-linked Node.js executable because
the upstream binary's ELF interpreter is absent in the Nix sandbox.

This graph needs `flag_alias`, so the oracle is Bazel 9.3.3. Both variants
compare 819 products cold, in a fresh workspace and on an empty HTTP cache
worker: 722 files in 52 package trees, 79 relative links, eight launchers
and ten copied sources. A symbolic `macro()` in `//tools/test:defs.bzl`
declares the eight `js_test` targets. The tests load Vitest through these
links in runfiles.

In the same checkout, Fazel verifies small package trees in place instead
of replacing them on each cache hit. This cut median warm build time for
the eight targets from [70.08 to 18.72 ms](benchmarks/VITEST_WARM.md).

`TestNodeRelease` selects Node.js 26.13.1 through `.nvmrc` and adds a
`js_binary` coverage helper. It compares 821 products and reconstructs the
SDK offline in a new checkout. The network test also starts a fresh HTTP
worker without the SDK or checksum list. It fetches both, restores 151
actions with zero BUILD evaluations and checks the products against Bazel.
To run this check and all eight tests offline in both loader modes:

```sh
nix develop -c env FAZEL_TEST_NETWORK=1 go test -count=1 -v -run '^TestNodeRelease$' ./integration
```

`TestJSRunBinary` adds a shared `//architect/datum:main_types` generator to
the eight tests. It sets `chdir = package_name()` and reads its input
relative to that package. Upstream `js_run_binary` uses `native.repo_name()`
to resolve the working directory and `Args.add_all(map_each=…)`
for the output directory and passes a JavaScript launcher with its runfiles
to `spawn_binary`. `bazel_lib`'s `output_files` selects the generated
declaration from a `js_library` by checking and indexing its `types`
output group. Its `platform_transition_filegroup` also selects the worker
runtime for `//architect/composer/concept_sdk:file_runtime_build`. A second
`js_run_binary` expands `$(execpath :file_runtime_script_dist/file_runtime.js)`
from its own `outs` and Vitest loads the generated module. `//ionic/api`
declares a `go_library` alongside the JavaScript library. Loading
`@rules_go//go:def.bzl` resolves the Go analyzer labels without running
Gazelle's `go_deps` extension or fetching the Go SDK.
The test compares 830 products with Bazel 9, including the transitioned directory.
A fresh HTTP worker restores 160 actions with downloads disabled and an
empty distdir. Editing the generator input reruns only its copy and the
generator. Those two actions need just coreutils, `spawn_binary` and the
patched `rules_js` archive. [Paired measurements](benchmarks/FRESH_WORKER_BENCHMARKS.md#repository-tools-and-patched-rules)
cover both Vitest and linked TypeScript.

`TestJSImageLayer` builds five uncompressed tar layers from `js_binary`
and Vitest's pnpm dependencies with upstream `js_image_layer`. It compares
824 Bazel 9 products, including the repository mapping, npm links, layer
manifests and tar bytes. A fresh HTTP worker restores 144 actions without
evaluating BUILD files. The test unpacks the restored layers together and
runs Vitest with `BAZEL_BINDIR=.` and the Nix store available. Editing the
entry point reruns its copy and the app archive, leaving the splitter and
four other tar actions cached. The [five-state benchmark](benchmarks/JS-LAYER_BENCHMARKS.md)
compares the 823 products Bazel writes on fresh disk and HTTP hits, and
all 824 when Bazel also writes the splitter's own unused-inputs list.

`TestPatchedVite` also loads `@npm//:vite/package_json.bzl` and patches
Vite 7.3.8 through `npm_translate_lock`. The upstream `aspect_rules_ts`
3.9.2 extension reads TypeScript 7.0.2's extracted `package.json`, adds
20 pinned native packages and generates `@npm_typescript`'s BUILD file
from a template. An upstream `ts_project` validates the configuration and
compiles `src/add.ts`, checking its `js_library` dependency for the
`transitive_typecheck` output group. All eight Vitest targets import the compiled JavaScript
in both loader modes and set `exec_properties` on `js_test`. Repository
rules read the root-relative patch `//:3rdparty/vite/vite.patch` even
though `3rdparty/vite` has its own BUILD file. Ordinary target dependencies
still respect package boundaries. `rules_js` copies the package with `bazel_lib`'s
`copy_directory` toolchain. The test compares 3,539 products across the
target and execution configurations with Bazel 9. A fresh HTTP worker
restores all 198 actions with an empty distdir and downloads disabled.
With a populated distdir, [median restore time](benchmarks/FRESH_WORKER_BENCHMARKS.md#typescript-sdk-directories)
fell from 4.91 s to 0.79 s across ten alternating pairs.
It can then recompile a TypeScript edit using the restored SDK without
the npm tarballs. Only the source copy and compiler rerun. Editing the
Vite patch reruns one action. The workspace registers upstream
`@llvm//toolchain:all` from `llvm` 0.8.27 with `rules_cc` 0.2.30 and
two local toolchains using `rules_venv` 0.40.0 and `rules_python` 2.5.2.
The JavaScript tests and `TestGofumpt` also register `@tf_toolchains//:all`
from `rules_tf` 0.0.10. The formatter gets the OpenTofu executable through
`@tf_toolchains//:tofu`'s `DefaultInfo.files_to_run` and compares the entire
`tf/def.bzl` after a two-hunk override against Bazel 9. These registrations don't require
building LLVM, Python runners or Terraform. `TestPatchedVite` and `TestOxfmt`
also load `aspect_gazelle_js` 2.0.0, `aspect_rules_lint` 2.9.1 and `rules_go`
0.65.0 before the JavaScript toolchains. This evaluates
`@default_rust_toolchains//...`, `@sarif_parser_toolchains//:all` and
`@go_toolchains//:all` without fetching a Rust or Go SDK or the SARIF parser.

`TestGazelleGoDeps` runs Gazelle 0.51.3's `go_deps` on a two-module
`go.work`. It compares `config.json`, `go_env.bzl`, `go_tools.bzl` and
`WORKSPACE` with Bazel 7.6 and 9.3.3 separately because their canonical
repository names differ. The Bazel 7 check disables the version gate for
`rules_go` 0.65.0, which declares Bazel 7.7 or later. Adding `go.work.sum`
invalidates analysis and reuses all four actions when the inputs agree.

`TestGazelleGoProxy` uses Gazelle 0.55.0's asynchronous Go proxy helper.
Fazel caches public versioned `.mod` files and verifies SHA-256 pins from
extension facts. In a [default-mode comparison](benchmarks/GAZELLE.md#gazelle-0550-and-the-public-go-proxy),
all nine repeat builds reused analysis, cutting median wall time from
321 ms to 16 ms. Failed optional downloads still trigger a retry.
`TestGazellePrivateCache` checks that Gazelle's commands share a writable
Go cache during analysis without changing the published repositories.

The [Go generator benchmark](benchmarks/GO-GENERATOR_BENCHMARKS.md)
uses `rules_go` 0.65.0 and Go 1.27.4. A genrule runs a `go_binary` built
from a small API library. All 397 products matched sandboxed Bazel 9.3.3,
including the compiled standard library. Cold builds took 71.278 s with
Fazel and 70.311 s with Bazel. Editing the library rebuilt four actions
in 544 ms versus 5.633 s. A [fresh HTTP worker](benchmarks/FRESH_WORKER_BENCHMARKS.md#go-sdk)
restores all nine actions without extracting the SDK. In a separate
[SDK benchmark](benchmarks/GO_SDK.md), reusing the tree inspected by
`rules_go` cut cold setup from 2.633 s to 1.884 s.

`TestGoGenerator` runs an embedded `go_test` in two shards and builds a
Linux cgo binary linked to a `rules_cc` library. The C compiler and cgo both use
the library's exported header and define. The binary prints `42`, and
all 810 products across the three targets match Bazel, including the
generated cgo sources and linked executable.

`TestVitestGoGenerator` feeds the schema to eight Vitest targets. Gazelle
0.51.3 builds its own tools, fetches `github.com/google/uuid` v1.6.0 from
a Nix-pinned Go module proxy, checks `go.sum` and generates the BUILD file
used by `//lib/goidc:goidc`. Its `REPO.bazel` metadata puts the module
version in the linked generator. `//ionic/api/ionclient:ion_sdk_gen` uses
upstream `go_context` to put the target OS and architecture in the schema.
The same build registers `rules_swift` 3.1.2 toolchains and runs
`//architect/processors/step_scene:compile_step_scene` as a `rules_python`
2.5.2 action tool. Its virtual environment links to the Nix-pinned Python
interpreter. Vitest checks that the generated scene preserves the order
of the C++ linker inputs forwarded through `PyCcLinkParamsInfo`.
All 1,230 products matched Bazel 9. A fresh HTTP worker restored all 170 actions
without the Go SDK archive or any BUILD evaluations.

With private Go caches, a BUILD edit used to rebuild Gazelle and fetch
UUID again. [Reusing those repositories](benchmarks/GAZELLE.md) cut median
wall time for the import benchmark from 17.93 s to 512 ms. The Vitest
fixture also verifies reanalysis after the module proxy is removed.

This comparison covers pure Go. When the registered LLVM implementation
is unsupported, `rules_go` sees an absent optional C++ toolchain. The Bazel
run omits LLVM registration and disables host C++ detection. A mandatory
request for that LLVM toolchain still fails.

`TestOpenTelemetry` builds `//lib/observability:observability` against
OpenTelemetry Go 1.48.0's OTLP/HTTP trace exporter. Gazelle 0.55.0 uses
`fast_imprecise` with [22 pinned modules](integration/otel.sum) from a
local file proxy. The graph contains 176 imported libraries, including
gRPC, grpc-gateway and Protobuf. Gazelle recognizes grpc-gateway's existing
BUILD file and grants sibling OpenTelemetry modules access to internal
packages through their own repository mappings.

All 920 products matched sandboxed Bazel 9.3.3 across
[six benchmark states](benchmarks/OTEL_BENCHMARKS.md). The first warm build
took 199 ms to verify and reuse the Go outputs. The next took 72 ms.
Bazel in batch mode took 6.970 s and 6.198 s, respectively.

A fresh HTTP worker restored 182 actions without the SDK archive or any
BUILD evaluations.
Renaming the consumer's exported variable reran one compilation.
The same worker then linked the exporter and built an OCI image with
`rules_img`. All 955 products matched, including the 22 module metadata
files and OCI tarball. The binary sent a trace to a local HTTP receiver.

The [OCI benchmark](benchmarks/OCI_BENCHMARKS.md) builds two small images
with `rules_img` 0.3.28. All 17 products matched Bazel 9, including the
compressed layers and OCI tarballs. Changing one configuration file reran
only its layer, manifest and tarball in 82 ms. `TestOCIImages` also checks
both unpacked layouts, relative blob links and executable runfiles packaged
by `image_from_binary` and `image_layer`. It registers upstream `rules_buf`
0.6.1 and APE 1.0.1 before resolving the image tools, including APE's
Cosmos metadata repository. A fresh HTTP worker restored all
16 actions and matched all 37 products, including the repository mapping.
Editing a file reachable only through runfiles symlinks rebuilt two layers
and one manifest.

The [Python OCI benchmark](benchmarks/PY-OCI_BENCHMARKS.md) packages
a `rules_python` 2.5.2 executable and its runfiles at
`//tools/oci/hermetic_python:image`. The fixture expects Python on `PATH`
at runtime. All 21 products matched Bazel 9, including the virtual
environment links, repository mapping and OCI tarball. With other checks
running, a fresh HTTP worker restored all 13 actions in 16 ms. Editing
the imported Python library reran four actions in 95 ms.

`TestOCIPull` uses the upstream `rules_img` extension to pull a pinned
base image from a loopback registry. It compares 12 products with Bazel 9.
After the registry shuts down, fresh disk and HTTP builds each restore
eight actions with zero BUILD evaluations.

The [multi-platform OCI benchmark](benchmarks/OCI-INDEX_BENCHMARKS.md)
uses `image_from_binary` with different scripts for Linux AMD64 and ARM64.
All 30 products matched Bazel 9 across five cache states, including both
configured output trees, the index, tarball and unpacked layout. A fresh
HTTP worker restored all 13 actions in 24 ms. An ARM64-only edit reran
six actions in 126 ms and reused the AMD64 branch.

The [Go OCI benchmark](benchmarks/GO-OCI_BENCHMARKS.md) builds
`//maestro/otel_collector:image` with an example
Go collector. `rules_go` cross-compiles the program for Linux AMD64 and
ARM64, then `rules_img` assembles the index, tarball and unpacked layout.
All 802 products matched Bazel 9, including both standard libraries and
the configured builder symlinks. A fresh HTTP worker restored 21 actions
without the Go SDK archive. An ARM64-only source edit reran seven actions
and restored 14. Cold builds took 69.84 s with Fazel and 63.86 s with
Bazel. A fresh checkout with a shared disk cache took 526 ms versus 11.36 s.

In the [TypeScript 7 benchmark](benchmarks/TYPESCRIPT_BENCHMARKS.md),
streaming directory outputs cut cold peak RSS from **411 to 135 MiB**.
With other Nix checks running, the eight targets built in 6.680 s cold,
102 ms in place and 256 ms in a fresh workspace. Bazel 9.3.3 in batch mode
took 15.030 s, 7.058 s and 6.890 s. An earlier comparison measured a drop
in fresh-workspace peak RSS from 583 to 34 MiB with streaming restores.
Changing the compiler to 5.8.2 reused 153 of 158 actions and matched all
957 Bazel products.

`TestTypeScriptDeclarations` adds three declaration-only `ts_project` targets.
The eight Vitest targets depend on `//architect/datum:main_types` and
`//architect/server/composer:main_types`, generated by `rules_ts`. The
composer project lists the same worker entry as an asset and runtime data.
Fazel shares the identical copy actions and builds the output even when
the source wins the runfiles path. A `prepare_closure` aspect follows `deps`
and `srcs` from a `js_library` and writes one source manifest per rule,
including a shared dependency. All eight tests run in both loader modes.
The Bazel 9 comparison covers 3,557 products including `main_transitive_typecheck`.
An incompatible dependency edit produces the TypeScript diagnostic `TS2322`.

`TestOxfmt` runs `//:format` using the `oxfmt` 0.83.0 binary generated by
`rules_js` from its [pnpm lockfile](integration/oxfmt/pnpm-lock.yaml).
The launcher expands `$(VERSION_FILE)` and `$(INFO_FILE)` through `bazel_lib`.
Rules can also use `ctx.version_file` and `ctx.info_file` as action inputs.
Changes to the volatile timestamp alone don't invalidate the action.
It compares the formatted JavaScript and build products with Bazel 9, then
runs the formatter from a fresh checkout using the HTTP cache. To also check
two releases of `copy_directory-linux_amd64` with the same filename, run
`nix develop -c env FAZEL_TEST_NETWORK=1 go test -count=1 -run 'Test(Oxfmt|CopyDirectoryReleases)$' ./integration`.

The [npm benchmark](benchmarks/NPM_BENCHMARKS.md) uses upstream `npm_import`
extension tags for all 51 distinct Linux x86-64 glibc packages in the npm
lockfile. It compares 51 tarballs, 51 extracted manifests and the generated
Vitest `package_json.bzl`. Changing `@vitest/pretty-format` from 3.2.7 to
3.2.6 reuses 101 of 103 actions.

The second workload runs `npm_translate_lock` on the original `rules_js`
3.6.1 monorepo lockfile with upstream yq 4.45.2. Fazel and Bazel build the
generated `defs.bzl` and seven root `resolved.json` files. The test also
compares all 114 files generated by the extension on a fresh HTTP worker.
Changing the root TypeScript resolution reruns two of eight actions.

A third workload loads the 907 generated link modules and calls upstream
`npm_link_targets` for production and development dependencies in all 14
workspace packages. It compares the ordered labels as JSON. Fazel evaluates
these modules in memory and caches their inputs. Returning to the original
lockfile restores the graph and all nine actions without evaluating BUILD files.

The fourth calls `npm_link_all_packages()` and builds a TypeScript app.
Eight package trees and ten relative links supply the compiler, Node types,
Chalk and JSONPath Plus, including transitive and peer dependencies. All
323 files and links match Bazel. Switching TypeScript from 5.8.2 to 5.6.3
reruns extraction, linking and compilation. The emitted JavaScript is
identical, so the Node action reuses its cached result.

`TestVenvSources` uses `rules_venv` 0.40.0's `py_library`, source aspect
and original mypy helper libraries. The [Python index](integration/venv)
uses `PyInfo` from `rules_python` 2.5.2. It includes a generated module in
the source checksums but excludes it from linting. Editing the shared
`mypy_modules.py` reruns only the checksum action. The [three-round benchmark](benchmarks/VENV_BENCHMARKS.md)
measured 214 ms cold, 6 ms in the same checkout, 16 ms in a fresh checkout
with disk cache, 19 ms on a fresh HTTP worker and 11 ms after the edit.

`TestVenvRuff` runs the same library through `rules_venv`'s `py_ruff_aspect`
and its required source aspect. The [Ruff benchmark](benchmarks/RUFF_BENCHMARKS.md)
compares the generated launcher, environment configuration, runfiles manifest
and check marker. Editing the Python source reruns only Ruff. Both tools
report `F821` for an undefined name.

`TestShellCheckAspect` applies `aspect_rules_lint` 2.9.1's ShellCheck and
Ruff aspects to a `rules_shell` library and a tagged Python filegroup.
The [lint benchmark](benchmarks/LINT_BENCHMARKS.md) compares both tool
links, human and machine diagnostics, exit codes
and SARIF reports. Disabling SC2086 in `.shellcheckrc` or fixing F821 in
`worker.py` reruns only the affected linter's three actions.
When alternating fresh checkouts with different Ruff flags in `lint.bzl`,
[caching both analysis graphs](benchmarks/LINT_BENCHMARKS.md#switching-worktrees-with-different-lint-rules)
cut median wall time from 495 ms to 13 ms across ten pairs.

`TestLicenseReport` uses `rules_license` 1.0.0's `licenses_used` macro and
`gather_licenses_info` aspect. The report covers 31 licenses shared across
native filegroups, including package defaults and an explicit empty list.
It compares the complete JSON with Bazel 7 (`applicable_licenses`) and
Bazel 9 (`package_metadata`) on cold, shared-disk and fresh HTTP builds.
With [4,095 licenses](benchmarks/LICENSE_ANALYSIS.md), indexing provider
depsets cut median cold build time from 2.254 s to 693 ms across 11 pairs.
The [five-state comparison](benchmarks/LICENSES_BENCHMARKS.md) adds a
checksum action and changes one nested filegroup's license assignment.

`TestAndroidManifests` runs the manifest helpers from `rules_android` 0.7.1
and checks that `android_library_macro` reserves its conditional `R.txt`
output at package load. The [Android benchmark](benchmarks/ANDROID_BENCHMARKS.md)
compares 256 generated manifests and their checksum index with Bazel 9.
Changing one minimum SDK version reruns only that manifest and the index.
This covers manifest generation, not Android SDK compilation or APK packaging.

At `3edaecd`, the cold and shared-disk comparisons covered **51 workloads and 6,294
products per cache state**: 30 Bazel 7 workloads and 21 Bazel 9 workloads.
The cold builds ran 2,408 actions. The shared-disk builds
restored 2,402 and reran only the six copies Skylib marks `no-cache`.
This counts `TestUpstream` and the tests using `checkProjectCaches`, including
both multi-platform OCI indexes and the OpenTelemetry exporter. It excludes
separate comparisons such as the combined Go and Vitest build.

`TestBuildifier` runs `//:format` with upstream `buildifier_prebuilt`
10.3.0.1 and Buildifier 10.3.0, registered after Protobuf and `rules_python`
in a pnpm workspace. It checks the formatted bytes against
Bazel 9.3.3 in both loader modes, including a fresh checkout with a warm
cache. In Bazel 9 mode it also compares the generated launcher.
`TestMultitool` runs the same binary via `rules_multitool` 1.11.1's
`workspace_root` wrapper. The extension renders the hub and platform
toolchain definitions from a lockfile. A fresh HTTP worker restores
both actions and runs the formatter in the new checkout.
The [large hub benchmark](benchmarks/MULTITOOL.md) compares 256 generated
tool links with Bazel after each BUILD edit.

`TestBashRunfiles` runs an upstream `rules_shell` 0.10.0 script both
directly and as a genrule tool. It sources Bazel 7's bundled Bash library
or Bazel 9's `rules_shell` wrapper and its companion POSIX library.
`TestGofumpt` runs gofumpt 0.12.0 and Ruff 0.17.6 through `rules_multitool`
and OpenTofu 1.11.6 through `rules_tf` 0.0.10 in a pnpm workspace. Ruff
uses `repository_ctx.symlink`. The OpenTofu rule reads its release checksums
and runs `tofu providers mirror` after extraction with an empty provider list.
The offline Bazel oracle gets an extra pin for the checksum list. Both Fazel
loader modes match Bazel's formatted Go, Python and Terraform files with
downloads disabled and all npm tarballs removed, including on fresh HTTP workers. Fazel
evaluates the adjacent `ts_project`'s version select only when compiling it.
The [formatter benchmark](benchmarks/FORMAT_BENCHMARKS.md) times `run //:format`
through the last file rewrite, including a fresh checkout with warm disk caches.

`TestTofuMirror` downloads `hashicorp/null` 3.2.4 with OpenTofu, compares
the signed provider ZIP and both JSON indexes against Bazel 9, then restores
the mirror on a fresh HTTP worker with repository downloads disabled.

```sh
nix develop -c env FAZEL_TEST_NETWORK=1 go test -count=1 -v -run '^TestTofuMirror$' ./integration
```

Set `USE_BAZEL_VERSION=9.3.3` to select Bazel 9 module names, built-in
module dependencies, `k8-opt-exec` paths and `TARGET_CPU` expansion.
Fazel defaults to 7.6.0.

The [Vitest build benchmark](benchmarks/VITEST_BENCHMARKS.md) times package
linking, launcher generation and data copies separately from running tests.
Changing one test file reuses 148 of 149 Fazel actions. Switching coreutils
versions reruns the ten copy actions. Switching back reuses the original
analysis and all 149 actions.

```sh
nix develop -c go test -count=1 -v -run '^Test(Vitest(SDK)?|NpmImport|PnpmTranslateLock|PnpmLinkTargets|PnpmLinkAllPackages)$' ./integration
```

Another test links a consumer against an external RE2 checkout through
`local_repository`, compares the executable and all 23 objects with Bazel
and runs the program.

RE2 2023-09-01 adds [registry dependencies](benchmarks/REGISTRY_BENCHMARKS.md). The
original `MODULE.bazel` requests Abseil, GoogleTest and Google Benchmark. Fazel resolves their
transitive dependencies, extracts the archives it needs and runs the upstream
Skylib configuration macros. Build the full root package in the Nix shell:

```sh
cp -R "$MODULE_RE2_SRC" "$demo/re2-modules"
chmod u+w "$demo/re2-modules"
(cd "$demo/re2-modules" && "$fazel" build --stats --cxxopt=-include --cxxopt=cstdint //:all)
```

Both tools use `-include cstdint` because this Abseil release uses `uintptr_t`
without including its header under GCC 16. The comparison covers 195 object
files, four libraries, 20 test binaries and `regexp_benchmark`.

The [Java tutorial](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/java-tutorial)
loads `java_binary` from `rules_java` 7.11.1. Both tools target Java 17 using
the Nix OpenJDK 21 runtime. The root package builds `ProjectRunner`; the
separate `cmdline` exercise expects a `//:greeter` library that the tutorial
asks you to add.

```sh
cp -R "$MODULE_JAVA_SRC" "$demo/java"
chmod u+w "$demo/java"
(cd "$demo/java" && "$fazel" build --stats //:all)
(cd "$demo/java" && "$fazel" run //:ProjectRunner)
```

The [Starlark interpreter](https://github.com/bazelbuild/bazel/tree/7.6.0/src/main/java/net/starlark/java)
builds 124 Java sources from Bazel 7.6.0, including its own
`StarlarkMethodProcessor`. [Nix](integration/starlark.nix) copies the original
packages, supplies a root module and binds 19 JARs from Bazel’s Maven lockfile
with `java_import`. AutoValue generates the implementation of `FileOptions`.
The four test targets run 608 JUnit cases and the interpreter’s `.star` suite.

The separate `StarlarkMethodProcessorTest` target runs 30 JUnit cases
against Java source files bundled as resources. Fazel builds `singlejar`
from the Java Tools 13.8 C++ sources and merges the resources into the
compiled class JAR. Editing one resource reruns only `singlejar`.

```sh
cp -R "$MODULE_STARLARK_SRC" "$demo/starlark"
chmod u+w "$demo/starlark"
(cd "$demo/starlark" && "$fazel" test \
  //src/test/java/net/starlark/java/spelling:SpellCheckerTest \
  //src/test/java/net/starlark/java/syntax:SyntaxTests \
  //src/test/java/net/starlark/java/eval:EvalTests \
  //src/test/java/net/starlark/java/eval:ScriptTest)
(cd "$demo/starlark" && "$fazel" test \
  //src/test/java/net/starlark/java/annot/processor:StarlarkMethodProcessorTest)
```

The [OR-Tools protobuf workload](integration/proto.nix) builds all 48
`proto_library` targets and their 48 `cc_proto_library` wrappers across
17 packages in Google OR-Tools 9.11. It uses the original BUILD files and
schemas with a root module that binds `@com_google_protobuf` to the pinned
Nix compiler and runtime. To build the MathOpt RPC library and run a C++
consumer that serializes and parses a `SolveRequest`:

```sh
cp -R "$MODULE_ORTOOLS_SRC" "$demo/ortools"
chmod u+w "$demo/ortools"
(cd "$demo/ortools" && "$fazel" build --stats //ortools/math_opt:rpc_cc_proto)
(cd "$demo/ortools" && "$fazel" run //:roundtrip)
```

`TestProtoImports` feeds a Starlark-generated textproto to `protoc --encode`
using the descriptor sets from a schema and its virtual import. It checks
both the text and the binary request against Bazel 7. `proto.encode_text`
supports nested structs and providers, repeated scalars and messages,
and maps with string or integer keys.

The [Bazel 9 descriptor benchmark](benchmarks/DESCRIPTORS_BENCHMARKS.md)
uses Protobuf 36.2's `proto_library` and `proto_descriptor_set` rules.
Nix derives BUILD declarations from the imports in all 49 OR-Tools schemas
and two well-known types. The upstream toolchain selects the official
Linux `protoc` and checks its version. `rules_cc` builds Protobuf's
`file_concat` tool in the exec configuration. Both builds produce the same
128,173-byte `ortools.pb`. Adding a GLPK field reruns three descriptor
actions and the merge. Both tools reject an undeclared direct import.

```sh
cp -R "$ORTOOLS_DESCRIPTORS_SRC" "$demo/descriptors"
chmod u+w "$demo/descriptors"
(cd "$demo/descriptors" && USE_BAZEL_VERSION=9.3.3 "$fazel" build --stats //:ortools)
```

The [Python benchmark](benchmarks/PYPROTO_BENCHMARKS.md) runs Protobuf's
`py_proto_library` aspect on the same 51 schemas. MathOpt imports
`model.proto` through a source-less library and a virtual import path.
The [consumer](integration/pyproto) uses `PyInfo` and default runfiles
to serialize and parse a `SolveRequest` with the pinned Python runtime.
All 105 products match Bazel 9.3.3, including 51 Python modules and 51
type stubs. A fresh HTTP worker restores 54 actions. The GLPK edit reruns
three `protoc` actions and the consumer.

The [Python action-tool benchmark](benchmarks/PYTOOL_BENCHMARKS.md) builds
an upstream `py_binary` in the execution configuration and runs it from a
Starlark action. All 111 products matched Bazel 9, including the serialized
request, launcher and virtual environment. A fresh HTTP worker restored
60 actions in 32 ms. Editing the tool's Python source reran one action.

```sh
cp -R "$ORTOOLS_PYTHON_SRC" "$demo/pyproto"
chmod u+w "$demo/pyproto"
(cd "$demo/pyproto" && USE_BAZEL_VERSION=9.3.3 "$fazel" build --stats //:request)
```

The [GLOP example](https://github.com/google/or-tools/blob/v9.11/ortools/glop/samples/simple_glop_program.cc)
builds the OR-Tools linear programming solver, including its presolver and
revised simplex implementation. Both tools compile Abseil and zlib from source.
GLOP uses Nix protobuf 27.5 for the newer text-format error API. The sample
maximizes `3x + y` and finds an optimum of 4 at `x = y = 1`.

```sh
cp -R "$MODULE_GLOP_SRC" "$demo/glop"
chmod u+w "$demo/glop"
(cd "$demo/glop" && "$fazel" run --cxxopt=-std=c++17 --cxxopt=-Wno-sign-compare \
  //ortools/glop/samples:simple_glop_program_cc)
```

The [CP-SAT runner](integration/cpsat_test.go) builds the integer solver with
the same toolchain. The tests check that it finds the minimum of `3x + 2y`
at `(2, 1)` for `2x + y >= 5` with both integers in `[0, 4]`. They also
check that the solver reports infeasibility when the bound rises to 13.

```sh
cp -R "$MODULE_CPSAT_SRC" "$demo/cpsat"
chmod u+w "$demo/cpsat"
(cd "$demo/cpsat" && "$fazel" build --stats --cxxopt=-std=c++17 \
  --cxxopt=-Wno-sign-compare //ortools/sat:sat_runner)
```

For SQLite 3.49.1, a one-line consumer `MODULE.bazel` pulls in the official
amalgamation ZIP. Both tools use the Bazel Central Registry’s `BUILD.bazel`
and `MODULE.bazel` overlays. To build all three registry presubmit targets
and run a query:

```sh
cp -R "$MODULE_SQLITE_SRC" "$demo/sqlite"
chmod u+w "$demo/sqlite"
(cd "$demo/sqlite" && "$fazel" build --stats @sqlite3//:sqlite3 @sqlite3//:shell @sqlite3//:sqlite3ext)
(cd "$demo/sqlite" && "$fazel" run @sqlite3//:shell -- :memory: 'SELECT sqlite_version();')
```

The [Bzlmod logging example](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/bzlmod/01-depend_on_bazel_module)
imports glog 0.5.0 through a repository alias. Its Starlark rule expands five
header templates. A transitive dependency, gflags 2.2.2, generates four more
headers with `awk`. Both libraries expose headers through virtual include paths.

```sh
cp -R "$MODULE_LOGGING_SRC" "$demo/logging"
chmod u+w "$demo/logging"
(cd "$demo/logging" && "$fazel" run //:main)
```

The [configuration examples](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/configurations)
build the same C++ library twice. Each wrapper changes a Skylib string flag,
and `select()` chooses the compiler define for that variant. A test wrapper
adds `new arg` as a single argument after `x`, `y` and `z`.

```sh
cp -R "$MODULE_TRANSITIONS_SRC" "$demo/configurations"
chmod u+w "$demo/configurations"
(cd "$demo/configurations" && "$fazel" build --stats //cc_binary_selectable_copts:app_with_feature1 //cc_binary_selectable_copts:app_with_feature2)
(cd "$demo/configurations" && "$fazel" test //cc_test:my-test)
```

The [enum generator](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/rules/generating_code)
uses `ctx.actions.run` to execute a Python tool. One action writes `values.h`
and `values.py`. The upstream C++ and Python programs consume those files:

```sh
cp -R "$MODULE_GENERATORS_SRC" "$demo/generator"
chmod u+w "$demo/generator"
(cd "$demo/generator" && "$fazel" build --stats //generating_code:all //generating_code/gen:enum_maker)
(cd "$demo/generator" && "$fazel" run //generating_code:p_maybe)
(cd "$demo/generator" && "$fazel" run //generating_code:c_maybe)
```

The same checkout has a [provider example](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/rules/depsets)
that loads `py_binary` from `rules_python` 0.25.0. Two libraries share a
dependency. Their custom provider passes seven files to the Python compiler,
with each shared file included once. Two more rules sum values from their
dependencies using mandatory and optional providers.

```sh
(cd "$demo/generator" && "$fazel" build --stats //depsets:d //mandatory_provider:n //optional_provider:n)
cat "$demo/generator/fazel-bin/depsets/d.out"
```

In the same workspace, `rules_cc` 0.0.9 builds a program from a generated
C++ source. The other commands run a random haiku generator, two programs
that read runfiles and a custom line-length test:

```sh
(cd "$demo/generator" && "$fazel" run //expand_template:hello)
(cd "$demo/generator" && "$fazel" run //executable:bazel_haikus)
(cd "$demo/generator" && "$fazel" run //runfiles:e)
(cd "$demo/generator" && "$fazel" run //runfiles:bin)
(cd "$demo/generator" && "$fazel" test //test_rule:80columns)
```

The [Make variables workspace](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/make-variables)
builds a C++ program as both a target and a tool. Its genrules use predefined
paths and a variable supplied by a Starlark `TemplateVariableInfo` provider.
The [shell generators](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/rules/computed_dependencies)
choose a filter from a rule attribute, hash the results and merge HTML.
Nix changes only the three shell interpreter lines so `grep`, `tr` and
`cat` are available in the empty action environment.

```sh
cp -R "$VARIABLES_SRC" "$demo/variables"
cp -R "$MODULE_FILTERS_SRC" "$demo/filters"
chmod u+w "$demo/variables" "$demo/filters"
(cd "$demo/variables" && "$fazel" build --stats //testapp:all)
(cd "$demo/filters" && "$fazel" build --stats //computed_dependencies:hash \
  //computed_dependencies:hash_no_space //computed_dependencies:hash_no_comments //actions_run:sh)
cat "$demo/filters/fazel-bin/computed_dependencies/"*.text
```

Two unmodified [Bzlmod examples](https://github.com/bazelbuild/examples/tree/c511c5d8659148c4d6ef715f24864c90cc25a6ab/bzlmod)
use their own `MODULE.bazel` files. One imports two checksummed CSV files
through module extensions, a local module and a repository alias. The other
generates a shell toolchain repository and writes the selected path. To try
both in the same Nix shell:

```sh
cp -R "$MODULE_DATA_SRC" "$demo/data"
cp -R "$MODULE_SHELL_SRC" "$demo/shell"
chmod u+w "$demo/data" "$demo/shell"
(cd "$demo/data" && "$fazel" build --stats //:all)
(cd "$demo/shell" && MY_SHELL_BIN_PATH="$BAZEL_SH" "$fazel" build --stats //:get_sh_path)
cat "$demo/data/fazel-bin/"*number "$demo/shell/fazel-bin/result"
```

Two more projects use an upstream [Python package manager](https://github.com/bazelbuild/examples/tree/b3cd1925b9623075a53a45cb82fc4df045d64275/bzlmod/utils/librarian).
Its module extension selects book editions requested by several modules.
The development dependency example excludes a transitive dev-only request,
so the two projects select different editions. Keep the sibling directory
layout used by `local_path_override`:

```sh
mkdir -p "$demo/utils"
cp -R "$MODULE_BOOKS_SRC/../utils/librarian" "$demo/utils/"
cp -R "$MODULE_BOOKS_SRC" "$demo/books"
cp -R "$MODULE_DEV_SRC" "$demo/dev"
chmod u+w "$demo/books" "$demo/dev"
for dir in books dev; do
  (cd "$demo/$dir" && "$fazel" build --stats //:all)
  cat "$demo/$dir/fazel-bin/books"
done
```

Six more workloads use [isolated upstream packages](flake.nix). Nix copies
the BUILD files, `.bzl` files and sources unchanged, omitting unrelated
workspace setup. The tests compare both FlatBuffers compilers, 46 objects and two headers,
Bazel’s runfiles sources and libraries, Skylib’s template outputs, C++ tests,
native wrappers and file copies, four packages of Bazel rule examples, and a small `rules_nodejs` fixture
genrule. The fixture measures startup and caching, not a Node.js build.

## Performance

The [generator benchmarks](benchmarks/EXEC_BENCHMARKS.md) build each tool twice: once
as a requested target and once in the optimized execution configuration.
All 57 files across both configurations matched Bazel on every build.
These are three-run medians at `2824988` in fresh workspaces, with Bazel
7.6.0 in batch mode. Run `./scripts/benchmark.sh --exec 3` to reproduce.

| Workload | Fazel cold | Bazel cold | Fazel warm | Bazel warm |
| --- | ---: | ---: | ---: | ---: |
| FlatBuffers | 14.893 s | 18.496 s | 26 ms | 3.353 s |
| Python enum generator and consumers | 331 ms | 3.870 s | 5 ms | 3.613 s |

The [runtime and generator benchmarks](benchmarks/RUNTIME_BENCHMARKS.md) compare
55 products across four workloads, including links to sources and generated
files. These are three-run medians at `5f20b54` with Bazel in batch mode. Timings
include running the build tools and exclude running the finished programs.
Skylib disables caching for six hard copies, so its warm builds repeat those actions.

| Workload | Fazel cold | Bazel cold | Fazel warm | Bazel warm |
| --- | ---: | ---: | ---: | ---: |
| Executable and test rules | 252 ms | 3.635 s | 5 ms | 3.314 s |
| Make variables | 268 ms | 3.349 s | 4 ms | 3.120 s |
| Shell generators | 13 ms | 3.353 s | 5 ms | 3.311 s |
| Skylib native wrappers and copies | 754 ms | 3.903 s | 12 ms | 3.122 s |

The [Java benchmark](benchmarks/JAVA_BENCHMARKS.md) compares eight files, including the
launcher, application JAR and 139.5 MB platform JAR. Both tools compile and
run the upstream `DumpPlatformClassPath` generator. Three-run medians at
`ed82c89` were **2.239 s cold and 129 ms warm** for Fazel, versus **6.670 s
and 4.079 s** for batch Bazel. All four Fazel actions hit cache in each
fresh warm checkout.

In five alternating rounds against `0021396`, limiting JIT compilation for
short-lived Java tools and hashing each streamed intermediate once reduced
cold wall time from **2.436 to 2.216 s**. Fresh warm builds fell from
**200.8 to 128.2 ms**, unchanged rebuilds from **166.5 to 94.56 ms**.
To reproduce at `ed82c89`, set `FAZEL_BENCHMARK_BASELINE` to the absolute
path of a `0021396` binary and run `BenchmarkJavaFootprint` below.

The [Starlark interpreter benchmark](benchmarks/STARLARK_BENCHMARKS.md) compares 124
products. Both tools build `ijar` and its bundled zlib from the Java Tools
13.8 BUILD files. The comparison includes the executable, 29 native objects
and all 23 interface JARs across the target and exec configurations. These
are three-run medians at `fe2e374` in fresh checkouts, excluding test execution.

| Interpreter build | Fazel | Batch Bazel 7.6.0 | Fazel actions restored |
| --- | ---: | ---: | ---: |
| Cold | 8.445 s | 16.677 s | 0 of 76 |
| Warm disk | 157 ms | 4.344 s | 76 of 76 |
| JUnit implementation edit | 147 ms | 4.334 s | 75 of 76 |
| Processor diagnostic edit | 4.305 s | 10.148 s | 71 of 76 |

Changing a JUnit status message reruns only `ijar`. The interface stays
identical, so every compiler hits cache. The test prints the new message
because it runs with the full JAR. Annotation processors also run from full
JARs: editing `StarlarkMethodProcessor` reruns its compiler and the four
JavaBuilder actions that use it.

The [Java resources benchmark](benchmarks/JAVA-RESOURCES_BENCHMARKS.md)
builds `StarlarkMethodProcessorTest` with 31 bundled Java source files.
All 30 timed builds matched 115 products. Three-run medians for Fazel and
batch Bazel 7.6.0 were 12.094 and 20.867 s cold, 336 ms and 8.683 s on
fresh HTTP workers, and 26 ms and 4.930 s after editing a resource.

Both configurations need the same 139.5 MB JDK platform JAR. On the earlier
71-product workload at `579db57`, sharing its generator and storing repeated
compiler arguments once reduced local cache records from 280,040,721 to
140,448,519 bytes, including a graph that
shrank from 130,365 to 50,077 bytes. Over five alternating rounds against
`623d48a`, cold wall time changed little (6.742 to 6.708 s). The two copies
of the generator previously ran in parallel.

The [OR-Tools protobuf benchmark](benchmarks/PROTO_BENCHMARKS.md) compares 292 products:
50 descriptor sets, 48 generated header/source pairs, 49 objects, 96 libraries
and a linked executable. These are three-run medians at `e3636ef` in fresh
checkouts. The benchmark covers the schema targets and their C++ consumer,
excluding solver implementations.

| OR-Tools build | Fazel | Batch Bazel 7.6.0 | Fazel actions restored |
| --- | ---: | ---: | ---: |
| Cold | 8.450 s | 12.794 s | 0 of 244 |
| Warm disk | 49 ms | 3.522 s | 244 of 244 |
| Add a field to `GlpkParametersProto` | 1.833 s | 5.377 s | 231 of 244 |

Storing repeated `protoc` arguments once reduced the cached graph from
176,764 to 133,209 bytes. Warm wall time changed little over 15 alternating
rounds against `271a0ae` (49.68 to 49.53 ms).

The [GLOP solver benchmark](benchmarks/GLOP_BENCHMARKS.md) compares 209 objects,
11 copied zlib headers, three generated C++ pairs and the executable. Changing
the objective to `5x + y` recompiles the example and relinks. Both executables
then report an optimum of 6. Three-run medians at `ffaca12`:

| GLOP build | Fazel | Batch Bazel 7.6.0 | Fazel actions restored |
| --- | ---: | ---: | ---: |
| Cold | 20.239 s | 26.081 s | 0 of 214 |
| Warm disk | 59 ms | 4.154 s | 214 of 214 |
| Objective edit | 2.732 s | 6.752 s | 212 of 214 |

Fazel now prioritizes work released by generators over queued independent
compiles and stores header path digests in the analysis cache. Against
`ded4333`, median warm analysis fell from 24.33 to 19.35 ms over 15
alternating pairs. Cold wall time varied more: the median fell from
22.29 to 21.75 s, with two of three pairs faster.

The [CP-SAT benchmark](benchmarks/CPSAT_BENCHMARKS.md) compares 307 objects,
seven generated C++ pairs, 11 copied headers and `sat_runner`. Enabling
tightened variable domains in the solver response recompiles the runner
and relinks it. Three-run medians at `52e4999`:

| CP-SAT build | Fazel | Batch Bazel 7.6.0 | Fazel actions restored |
| --- | ---: | ---: | ---: |
| Cold | 84.677 s | 95.549 s | 0 of 316 |
| Warm disk | 112 ms | 4.853 s | 316 of 316 |
| Runner edit | 5.331 s | 9.902 s | 314 of 316 |

Reusing buffers for medium cache hits and staging link inputs in parallel
reduced median warm wall time from 122.4 to 113.5 ms over 11 alternating
pairs against `832ae2e`. The runner edit took 5.054 s versus 5.201 s over
three pairs.

The [analysis benchmark](integration/cpsat_test.go) changes a BUILD comment
in each checkout and requires all 316 actions to hit cache. Keeping direct
headers on compiled libraries and visiting shared dependencies once per
consumer cut median CP-SAT analysis from **121.7 to 92.38 ms** over nine
alternating pairs against `52e4999`. The provider-only control measured
56.99 and 57.07 ms respectively.

The [configuration benchmark](benchmarks/TRANSITIONS_BENCHMARKS.md) builds ten targets
from six packages. All 11 products matched across four output trees, including
the configuration hashes in the paths. Three-run medians at `00bfa43` were
**271 ms cold and 6 ms warm**, versus **3.734 s and 3.422 s** for Bazel in
batch mode. Fazel restored all 11 actions in each fresh warm checkout.

The [split benchmark](integration/transitions_test.go) evaluates 512 targets
under 16 settings. One file records the selected attributes, provider values
and output paths of all 8,192 variants for comparison with Bazel. Sharing
BUILD bytecode and releasing resolved inputs reduced median cold analysis
from **148.7 to 92.23 ms**, peak RSS from **56.74 to 40.62 MiB** and cold
wall time from **159.4 to 101.1 ms**. Fresh warm builds took about 8 ms
in both versions. To reproduce the nine alternating rounds at `00bfa43`, set
`FAZEL_BENCHMARK_BASELINE` to the absolute path of a `211d0ee` binary and
run `BenchmarkSplitAnalysis` below.

The same benchmark also measures the cost of restoring the generated file.
Fazel now stores large literals as raw bytes alongside the JSON graph and
hashes their contents directly. In 15 alternating rounds from `75eda46` to
`0e49c48`, fresh warm analysis fell from **2.397 to 1.142 ms**, execution
from **2.850 to 1.267 ms**, and wall time from **7.932 to 5.918 ms**.
Cold wall time was 101.1 and 99.91 ms respectively. Use the same command
with the `75eda46` baseline and `-benchtime=15x`.

The [module extension benchmarks](benchmarks/EXTENSIONS_BENCHMARKS.md) include
running the upstream Python package manager. Across three rounds at
`fe71e74`, the two projects took **84 and 90 ms cold**, versus **2.180
and 2.128 s** for Bazel in batch mode. Both restored in **5 ms** with
Fazel, versus **2.112 and 2.105 s** with Bazel.

The [provider benchmarks](benchmarks/PROVIDERS_BENCHMARKS.md) took **127 ms cold and
6 ms warm** for the three upstream examples. A separate synthetic graph
uses the same library rule across 128 packages. Fazel keeps the dependency
graph until a consumer needs an ordered file list. For the final action,
staging 2,048 inputs in parallel reduced median execution from 237 to 218 ms
and cold wall time from 305 to 290 ms. Warm wall time was 14 ms in both
three-run samples (`ffa0a84` and `ab9c629`). Bazel took 3.408 s cold and
3.024 s warm in the second sample. Run `./scripts/benchmark.sh --providers 3`.

Binding Starlark action methods only when a rule uses them reduced cold
analysis of the same graph from **59.16 to 54.12 ms** in 16 alternating
rounds. To isolate analysis, request the final library without the shell
action. Set `FAZEL_BENCHMARK_BASELINE` to the absolute path of a binary
from `895c50b`, then run `nix develop -c go test -run '^$' -bench
'^BenchmarkProviderAnalysis$' -benchtime=16x ./integration`.

The [location benchmark](integration/macros_test.go) expands 512 arguments
that name a configuration file alongside a 4,096-file asset group. Indexing
the rule's labels once and expanding only the requested files cut median
cold analysis from **48.77 to 12.67 ms** over 11 alternating pairs
(`4e7b2a9` vs `029fd1d`). All 22 argument files matched Bazel 7.6.0.
Set `FAZEL_BENCHMARK_BASELINE` to the absolute path of a `4e7b2a9` binary
and run `nix develop -c go test -run '^$' -bench '^BenchmarkLocationAnalysis$'
-benchtime=11x ./integration`.

The [C++ runtime benchmark](integration/conversion_test.go) changes a BUILD
comment while retaining the repositories and action cache. Its 256 rules
use `rules_cc` 0.2.30 to request an optional runtime. Remembering that no
registration matched in this configuration cut median reanalysis from
**2,764 to 581 ms** over 11 alternating pairs. All 22 builds restored 256
actions and matched Bazel 9.3.3. Set `FAZEL_BENCHMARK_BASELINE` to a
`6dce1b6` binary and run `nix develop -c go test -run '^$' -bench
'^BenchmarkCCRuntimeAnalysis$' -benchtime=11x ./integration`.

The [linker input benchmark](integration/conversion_test.go) merges 2,048
leaves and checks the order of all 4,095 native C++ libraries against
Bazel 7.6.0. Indexing linker inputs by owner instead of scanning every
previous input cut median cold analysis from **1,438 to 74.51 ms** over
11 alternating pairs. Set `FAZEL_BENCHMARK_BASELINE` to a `73cb0e1` binary
and run `nix develop -c go test -run '^$' -bench '^BenchmarkLinkerInputAnalysis$'
-benchtime=11x ./integration`.

The [runfiles benchmark](integration/runfiles_test.go) builds four repository
mappings for an extension with 8,192 siblings, 512 of them dependencies.
Filtering aliases once per shared mapping cut median cold analysis from
**446.9 to 51.60 ms** over 11 alternating pairs (`56f8f76` vs `c9eae24`).
All 88 manifests matched Bazel 7.6.0 with `--noenable_workspace`.
Set `FAZEL_BENCHMARK_BASELINE` to a `56f8f76` binary and run
`nix develop -c go test -run '^$' -bench '^BenchmarkRepoMapping$' -benchtime=11x ./integration`.

The [generated header benchmark](benchmarks/HEADERS_BENCHMARKS.md) adds a synthetic
library with 256 C++ sources, 1,024 checked-in headers and one header from
the same upstream generator. Sharing each ordered header list across compiler
actions reduced median warm analysis from **36.4 ms to 3.6 ms** and warm
wall time from **64 ms to 25 ms**. Cold builds went from 634 ms to 607 ms.
These are separate three-run samples at `dc157c2` and `a673521`. All 259 files
matched Bazel. `./scripts/benchmark.sh --headers 3` now checks a separate
exec launcher as well, for 260 files.

The [header closure benchmark](integration/headers_test.go) uses `rules_cc`
0.0.9 to build 2,048 header-only libraries in 128 overlapping layers. Fazel
now collects transitive headers only for targets that compile sources.
Over seven alternating rounds with eight jobs, cold analysis fell from
**198.3 to 37.62 ms**, peak Fazel RSS from **129.7 to 34.06 MiB**, and cold
wall time from **316.6 to 143.6 ms**. Fresh warm builds took 10.37 and
9.99 ms respectively. The object and executable matched Bazel on every build.
For the comparison, set `FAZEL_BENCHMARK_BASELINE` to an absolute path to
a `5f20b54` binary and run `BenchmarkHeaderClosure` below.

On [RE2 with Abseil, GoogleTest and Google Benchmark](benchmarks/REGISTRY_BENCHMARKS.md),
Fazel built `//:all` in **15.565 s cold and 65 ms warm**, versus Bazel’s
**20.590 s and 4.041 s**. These are three-run medians in fresh workspaces
at `e313b7e`, with Bazel 7.6.0 in batch mode. All 220 products matched,
and Fazel restored all 220 actions on every warm build. Cold analysis
including extraction and patching took 166 ms. Warm analysis took 15 ms.

In a separate 16-round comparison alternating `cf0485c` and `e313b7e`,
storing repeated compiler flags and object paths once shrank the cached
graph from 966,798 to 206,906 bytes. Median warm analysis fell from
9.75 to 7.01 ms. Each invocation restored all 220 actions in a fresh
workspace from the same local action cache.

The [SQLite benchmark](benchmarks/SQLITE_BENCHMARKS.md) took **3.967 s cold and 17 ms
warm** with Fazel versus **7.194 s and 3.343 s** with Bazel in batch mode.
Both objects, the static and shared libraries and the shell matched in all
three rounds at `09da178`. Cold analysis, including ZIP extraction and
registry overlays, took 49 ms.

The [glog and gflags benchmark](benchmarks/LOGGING_BENCHMARKS.md) took **1.110 s cold
and 8 ms warm** with Fazel, versus **4.363 s and 3.278 s** with Bazel in
batch mode. All nine generated headers, eleven objects and the executable
matched across three rounds at `bbbcde4`.

Fazel schedules heavier ready compilations first, estimating cost from source
size and declared headers. In a separate comparison alternating `921f714`
and `231f493` over three rounds with 16 workers, median cold time fell
from 11.290 s to 9.912 s. Warm time went from 45 ms to 47 ms.

To measure repository setup separately, we requested Abseil’s `config`
headers and GoogleTest’s `LICENSE` from RE2 without compiling anything.
Reusing a directory handle and copy buffer during extraction cut median
cold analysis from **178 to 125 ms** over eight alternating rounds at
`bbbcde4` and `1751f4e`. All 1,806 extracted files matched. Compare two
binaries with `nix develop -c python3 -B scripts/benchmark_archives.py ./before ./after`.

### Earlier compiler benchmarks

These are medians of three builds per compiler workload at `8d6c646` in fresh
workspaces on a Ryzen 9 7940HS. Bazel starts a fresh JVM in batch mode; the warm numbers
include startup, analysis and restoring the requested outputs.

| Upstream targets | Cache | Fazel | Bazel 7.6.0 |
| --- | --- | ---: | ---: |
| RE2 | Cold | 4.087 s | 7.256 s |
| RE2 | Warm disk | 0.019 s | 3.001 s |
| Brotli | Cold | 1.225 s | 4.192 s |
| Brotli | Warm disk | 0.017 s | 3.003 s |

The [earlier upstream report](benchmarks/UPSTREAM_BENCHMARKS.md) covers nine workloads
and 58 products. Its FlatBuffers run reused the target compiler, so use the
[new timings](benchmarks/EXEC_BENCHMARKS.md#stage-medians-ms) for that workload.
Regenerate the suite with
`./scripts/benchmark.sh --upstream 3`. [BENCHMARKS.md](benchmarks/BENCHMARKS.md)
records the genrule suite and 100,001-target catalog.

On that catalog, a single fresh-worktree run at `8783cee` took **26.143 s**
cold and **10.892 s** warm with Fazel, versus **104.711 s** and **21.557 s**
with Bazel. All 100,001 artifacts matched. The report also lists the earlier
sample, where both tools were faster on the warm build.

In a separate [cold staging comparison](benchmarks/BENCHMARKS.md#execution-tree-staging),
the catalog took **110.386 s** with a private tree per action, **23.102 s**
with a shared tree and **22.250 s** with a shared tree and deferred cleanup.
All three produced identical files. These are single samples.
Run `nix develop -c python3 scripts/benchmark_staging.py --rounds 3` to
compare isolated and shared staging, then measure deferred cleanup separately.

[Packing the catalog graph](benchmarks/BENCHMARKS.md#compact-genrule-graphs)
cut the record from 35.0 MB to 2.47 MB. Median unchanged build time fell
from 827 to 665 ms over nine pairs. The single cold build used 161 MiB less
peak memory but took 6.37 s longer.

The [recursive discovery benchmark](integration/discovery_test.go) builds
`//...` across 128 packages and 4,096 non-package leaf directories. Fazel
now scans directories with up to eight workers and skips probing for missing
BUILD files. Over seven alternating rounds with eight jobs, all 128 products
matched Bazel. Timings exclude creating the Git worktrees.

| Workspace and cache | Analysis before → after | Wall time before → after |
| --- | ---: | ---: |
| Fresh, cold | 79.70 → 13.96 ms | 116.4 → 51.83 ms |
| Fresh, warm disk | 75.45 → 11.83 ms | 86.63 → 24.53 ms |
| Unchanged, warm disk | 59.32 → 9.79 ms | 63.57 → 13.01 ms |

To reproduce at `5ea34dd`, set `FAZEL_BENCHMARK_BASELINE` to the absolute
path of a binary from `5a890c0` and run `BenchmarkDiscovery` below.

The [memory benchmark](integration/memory_test.go) builds 128 files of 2 MiB
and feeds them into a final action. Streaming large outputs reduced peak
memory in all three scenarios. These are medians over five alternating
rounds with eight workers. RSS covers the Fazel process alone. All 129
files matched Bazel after each build.

| Workspace and cache | Peak RSS before → after | Wall time before → after |
| --- | ---: | ---: |
| Fresh, cold | 77.27 → 14.88 MiB | 198.4 → 174.7 ms |
| Fresh, warm disk | 49.29 → 13.30 MiB | 72.25 → 62.12 ms |
| Unchanged, warm disk | 81.47 → 13.38 MiB | 89.05 → 48.85 ms |

To reproduce at `8ef65fc`, set `FAZEL_BENCHMARK_BASELINE` to the absolute
path of a binary from `fe71e74` and run `BenchmarkMemory` below.

The same benchmark now measures a second unchanged build and an edit to
the final command. In 13 alternating rounds against `21f613c` on Linux
with Btrfs, the first warm build still took 37 ms to verify all 256 MiB.
Reusing those digests cut the next build from 32.95 to 6.70 ms. The edit
restored 128 intermediates and reran one action in 84.00 ms, down from
97.40 ms. All 129 products matched Bazel on each of the 130 timed builds.

`BenchmarkGroupedOutputs` models four compilers producing 128 MiB across
12 files, plus an index consuming them all. Fazel streams each output group
as one checksummed record. A fresh worker verifies the entire group before
publishing any member. An unchanged checkout verifies the published files
against the record checksum, then reuses their local identities.

Nine alternating pairs against `afff9d8` with eight workers matched all
13 Bazel products in all 90 timed builds. Cold, first warm and fresh disk
builds were faster in every pair. The downstream edit still needs to stage
all 128 MiB and was slower in six pairs. Medians for the Fazel process:

| Workspace and cache | Peak RSS before → after | Execution before → after | Wall time before → after |
| --- | ---: | ---: | ---: |
| Fresh, cold | 387.0 → 15.94 MiB | 179.5 → 110.7 ms | 225.0 → 116.0 ms |
| Unchanged, first warm | 267.8 → 15.94 MiB | 83.61 → 42.91 ms | 113.4 → 47.37 ms |
| Unchanged, repeat | 15.94 → 15.94 MiB | 0.475 → 0.485 ms | 4.778 → 4.746 ms |
| Index command edit | 15.94 → 15.94 MiB | 64.76 → 68.18 ms | 69.62 → 72.47 ms |
| Fresh, warm disk | 139.5 → 15.94 MiB | 65.44 → 60.35 ms | 83.81 → 64.92 ms |

With 256 MiB of **source inputs** instead, parallel hashing and bounded
buffering reduced median cold time from 519 ms to 265 ms and unchanged
rebuild time from 276 ms to 29 ms. Warm peak RSS fell from 266 MiB to
11 MiB. These are five-run medians at `7d916ec` and `a65e839` with eight
workers. `BenchmarkSources` compares all 128 checksum files against Bazel.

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
| `build`, `run`, `test`, `//:all`, `//...`, `--jobs`, `shard_count` | Query commands and manifest-only execution |
| `.bzl` macros, `native`, `glob`, `subpackages`, `package`, `exports_files`, `alias`, `local_repository`, WORKSPACE `http_archive` | General WORKSPACE macros and arbitrary network fetches |
| Symbolic `macro()` with typed attributes, `configurable`, label defaults, visibility forwarding and selected `inherit_attrs` sources | Finalizers, full macro visibility and naming enforcement, and arbitrary native attribute inheritance |
| `bazel_dep`, local registry selection with `max_compatibility_level`, `local_path_override`, `single_version_override`, pinned `archive_override`, `use_extension`, `use_repo`, `override_repo`, `inject_repo`, `use_repo_rule`, pinned `http_file`, `http_jar` and `http_archive` | Simultaneous versions of a module, Git overrides, network registries |
| `tag_class`, label and label-list tags, `module_ctx.modules`, dev dependencies, `repository_rule` attributes, `path`, `workspace_root`, `which`, `execute`, `read`, `delete`, generated files and `symlink` to files within the repository | Arbitrary absolute host commands and links to other repositories or directories |
| `repository_ctx.download` and `module_ctx.download` with SHA-256 or SHA-256/384/512 integrity pins, `block = False` and `wait()`; automatic public npm, GitHub release asset and pinned registry archive downloads | Arbitrary network downloads |
| `repository_ctx.download_and_extract` with SHA-256/384/512 pins, `canonical_id`, `stripPrefix`, additional archives in separate new directories, reads, file writes and `repository_ctx.template` | Overlapping extractions and extraction into a writable command tree |
| Root and dependency `register_toolchains` labels, `:all` and recursive `...` patterns, toolchain type aliases, Linux x86-64 execution, Go cross-compilation, `ToolchainInfo`, `ctx.toolchains` and named `ctx.exec_groups` for rules and aspects | General cross-compilation and automatic execution groups |
| `target_compatible_with` and `config_setting.constraint_values` with strings, `Label` values and aliases resolved for the selected target platform | General execution platform selection |
| `toolchains` with `TemplateVariableInfo` in genrules and C++ `copts`, `ctx.var` for `COMPILATION_MODE`, `TARGET_CPU`, `BINDIR` and `GENDIR` | Full Make variable expansion |
| Computed private label and label-list defaults, `values` constraints for strings and integers, forward references in `select` | Configurable attributes as inputs to rule transitions |
| `rule(outputs=...)` dictionaries and callbacks with typed attributes, `%{name}`, `%{dirname}`, `%{basename}` and single-valued string, label or output placeholders | Computed defaults as callback inputs |
| `subrule()` calls from rules, aspects and other subrules, private file, target and executable dependencies, fragments and local toolchains | General execution-platform selection, custom transitions on subrule attributes and profile-guided builds |
| Starlark rule and attribute transitions, `config.none()`, named splits including label dictionaries, `ctx.split_attr`, `ctx.build_setting_value`, `flag_values`, native `cpu`, `compilation_mode`, `platform_suffix`, `platforms` and `test_arg`, host settings and local host execution priority | Arbitrary execution platforms, command-line overrides for Starlark settings and changing native options other than `compilation_mode` inside exec configurations |
| Custom `rule` implementations with label, label-keyed dictionary, output, string, string list, boolean and integer attributes, `allow_files` extension lists, `provider` fields and initializers, `DefaultInfo`, named output groups and transitive file, string or provider depsets (default, preorder, postorder and topological) | Arbitrary depset elements |
| Aspects with list or callable `attr_aspects`, `apply_to_generating_rules`, configured `ctx.rule.attr`, `ctx.rule.file`, `ctx.rule.files` and `ctx.rule.executable`, private attributes, toolchains, actions, Make and location expansion, `required_providers`, `provides`, `requires`, `required_aspect_providers` and dynamic `toolchains_aspects` on genrules; `config_common.FeatureFlagInfo` in `flag_values` | Public aspect parameters and complete native rule attribute inspection |
| Starlark `executable` and `test` rules, `ctx.outputs.executable`, `args`, `DefaultInfo`, `ctx.runfiles` with `collect_data` and `collect_default`, workspace and root symlinks, `merge`, `merge_all` and `ctx.expand_location` with predeclared outputs, `srcs`, `deps`, `implementation_deps`, `tools`, aliases and explicit targets | Full test attributes and runfiles conflict policies |
| `ctx.bin_dir.path`, `ctx.configuration.default_shell_env`, `ctx.actions.write`, `expand_template`, `declare_file`, `run_shell`, `run`, `FilesToRunProvider` tools and rule or aspect `_validation` outputs | Resource-aware scheduling and full action APIs |
| `Args.use_param_file`, `set_param_file_format` and `ctx.actions.write` with `Args`, including generated directory inputs | Custom `--min_param_file_size` and persistent workers |
| `Args.add`, `add_all` and `add_joined` with labels, scalar values, formatting, deduplication, automatic tree expansion, `map_each` with scalar captures and `DirectoryExpander.expand` | Lambdas and complex captures in tree callbacks |
| `declare_directory` alongside files and other trees in one action, tree members linking relatively to declared regular generated inputs, `declare_symlink` with an absolute or relative in-tree `target_path`, `symlink(target_file=…)` for files | Other tree links and arbitrary relative links outside the output tree |
| Linux `rules_go` 0.65.0 `go_library`, `go_binary` and embedded `go_test`, Go generators as exec tools and cgo with local GCC and `cc_library` dependencies | Mandatory LLVM toolchains and general cgo support |
| Native `py_binary`, `py_library` and `py_test` with local Python 3, Bazel 7's launcher, the `rules_python` 0.25.0 `py_binary` macro and `rules_python` 2.5.2 libraries and executables with runtime environment or pinned `interpreter_path` toolchains | Arbitrary Python runtimes, zip launchers and full `rules_python` support |
| Bzlmod `rules_java` 7.11.1 binaries, libraries and tests with `.java` sources, `resources`, `resource_strip_prefix`, `deps`, `runtime_deps`, `exports`, `javacopts`, `jvm_flags`, JUnit or a test main, and Java binaries as genrule tools | Other Java toolchains, `classpath_resources` and deploy JARs |
| `java_import` with upstream `ijar` for compilation and full runtime JARs, `java_plugin` with a processor class, `plugins` and `exported_plugins` | `generates_api` processors and full Starlark `JavaInfo` APIs |
| `cc_library`, `cc_binary`, `cc_test` with Nix GCC; `include_prefix`, `strip_include_prefix`, `copts`, `--cxxopt`, `-c fastbuild`, `-c opt`, `-c dbg` | Custom C++ toolchains and full C++ rule attributes |
| Package and target `features` and repeatable `--features` for `default_compile_flags`, `default_link_libs`, `no_copts_tokenization`, `random_seed`, `supports_start_end_lib` and `treat_warnings_as_errors`, including `alwayslink` archives | Arbitrary toolchain feature graphs |
| Local GCC `cc_common.configure_features`, `is_enabled`, C/C++ compile and static archive command lines and environments, static `CcInfo` creation and merging, `rules_cc` 0.2.30 `cc_common.compile`, Starlark `cc_library` and statically linked `cc_binary` and `cc_test` targets | Custom C++ toolchains, header modules, full `CcInfo` inspection and general `cc_common.link` |
| `proto_library` descriptor sets, direct import checks, `import_prefix`, `strip_import_prefix`, `cc_proto_library` with Nix protobuf 21.12 or 27.5, and Protobuf 36.2 Starlark descriptor merging and `py_proto_library` with a registered Python language toolchain | Java proto generation, building the Python runtime from source and full `ProtoInfo` APIs |
| `filegroup`, multi-output `genrule`, `tools`, `cmd_bash`, `$(location)`, `$(execpath)`, `$(rootpath)`, `$(rlocationpath)` | Windows command variants |
| Shell rules, `test_suite`, `package_group` package patterns, cross-package `config_setting`, `select` and the default Linux exec transition | Nested package groups and other language rulesets |

`ctx.actions.run` and `ctx.actions.run_shell` start with an empty environment.
`use_default_shell_env = True` adds the configured tool `PATH`. Explicit
`env` entries override defaults and participate in the action cache key.
For rules that rely on a shell wrapper, use `--shell_executable=/absolute/path`
with `build`, `run` or `test`. Changing the wrapper invalidates `genrule`
and `run_shell` actions without forcing unrelated actions to rerun.

`ctx.actions.run` accepts an `unused_inputs_list` file produced by the
action or supplied as an input. Fazel uses the listed execution paths to
skip content checks in the action key. Tools and the list itself remain
dependencies. A cache miss still stages every declared input, so the tool
can select a different set of files on the next run.

`test` runs tests and their shards concurrently up to `--jobs`. Each has
its own runfiles and temporary directory. Fazel prints buffered logs in
target and shard order, including failures. With `shard_count` from 2 to
50, the runner uses `TEST_SHARD_INDEX` and `TEST_TOTAL_SHARDS` to divide
the tests and must touch `TEST_SHARD_STATUS_FILE` to confirm support.
Starlark executables can return `RunEnvironmentInfo` or `testing.TestEnvironment`.
Fazel reads inherited variables at launch, including on analysis hits.
If a variable is unset, the provider's explicit value applies.

`run` and `test` start programs in the workspace directory of a temporary
runfiles tree. `run` also exposes sibling default outputs beside the launcher.
Pass absolute paths for files outside the tree. External sources and
generated files appear next to the main repository under their canonical
repository names. Use `$(rlocationpath …)` for paths relative to `RUNFILES_DIR`.
Tests have `TEST_SRCDIR`, `TEST_WORKSPACE`
and `TEST_TMPDIR` set. Declare runtime files with `data` and shell libraries
with `deps`. Fazel uses `_main` for projects with `MODULE.bazel` and reads
literal `workspace(name = "...")` declarations in legacy projects.
Starlark consumers can request `FilesToRunProvider.runfiles_manifest`
and the Bzlmod `repo_mapping_manifest` as action inputs. The shared graph
stores logical paths. Fazel resolves absolute manifest destinations in
the receiving checkout and caches the resulting text locally.
Repository mappings include aliases from transitive dependencies, even
when only a root symlink names the destination. Bazel 9 mode groups
consecutive sibling repositories with a shared mapping under a wildcard
such as `+tool+*`. Bazel 7 mode lists each repository separately.
`inject_repo` adds a new
name to an extension's repositories; `override_repo` replaces a generated
one. Both resolve through the root module's imports.

In a binary or test’s `args`, `$(location …)` expands to a runfiles path.
Fazel splits quoted arguments and passes them before any arguments after `--`.

`genrule.tools` and Starlark labels with `cfg = "exec"` default to `opt`
and omit target `--cxxopt` flags. Changing the target mode can reuse
these cached tools. A tool's own transition can change Starlark settings
and compilation mode. Its nested tools inherit the settings and start in
`opt` again. `TestNestedExecTransitions` compares the resulting output
paths with Bazel 7 and 9. Each configuration has its own `fazel-out/<configuration>/bin/`.
After a successful build, `fazel-bin` points to the requested configuration.
Switching modes keeps the other modes' outputs available for reuse.
`TestGoPlatformToolchains` compares toolchain
selection, `BINDIR` and `TARGET_CPU` for the host and the `rules_go`
`linux_amd64` and `linux_arm64` platforms against Bazel 9. Registrations
can use `rules_go` CPU aliases in both execution and target constraints.
Fazel checks `exec_compatible_with` against the host, including when the
target is ARM64. `rule()` and `exec_group()` take strings in a list or
tuple. Target attributes also accept `Label` values. Host and target
constraints apply `constraint_setting` defaults independently. Starlark
rules can inspect `ConstraintSettingInfo.has_default_constraint_value` and
pass `ConstraintValueInfo` to `ctx.target_platform_has_constraint`. Aliases
of settings, values and platforms resolve to the same hashable providers,
including after a platform transition. `PlatformInfo` preserves the parent
chain and declaration order in its printed constraints. Bazel 7 mode exposes
the legacy `to_json()` and `to_proto()` methods on these providers.
The C++ toolchain only targets Linux x86-64.

`ctx.actions.run` passes arguments directly to the executable. Tool runfiles
participate in the action cache key and are staged on a cache miss. Both
`run` and `run_shell` honor `no-cache`, `no-remote` and `no-remote-cache`
execution requirements. For `no-sandbox` actions, Fazel also publishes generated
tools' runfiles beside their executables so installed launchers work after
execution-tree cleanup. Links to sources and generated files are recreated
in each checkout using their logical targets. The Nix
package and shell set `FAZEL_PYTHON` to the interpreter used in Python launchers.

Set `BAZEL_REGISTRY` to a local Bazel registry directory and `BAZEL_DISTDIR`
to the directory containing downloads under their URL basenames. The Nix shell
sets both. Fazel reads transitive module metadata, selects the highest requested
version within a single compatibility level and loads sources only when a
label needs them.

Fazel checks the read-only distdir and shared local cache first. It downloads
missing pinned module archives from the HTTPS URLs in the local registry's
`source.json` files, public npm tarballs from `https://registry.npmjs.org`,
versioned Node.js distributions from `https://nodejs.org/dist/`,
Go SDK archives from `https://dl.google.com/go/` and pinned
GitHub release assets and source archives (`.tar.gz` or `.zip`) used by
`archive_override`, `http_file`, `http_jar`, `http_archive`,
`repository_ctx.download` or `repository_ctx.download_and_extract`.
For a list of pinned URLs, the first filename determines the distdir
lookup. Fazel tries supported public URLs with that filename in order,
including when the list starts with a private mirror.
Two releases can share a filename such as `copy_directory-linux_amd64`.
If the distdir has a different version, Fazel looks up the requested release
by checksum and fetches it if needed. It verifies downloads before publishing
them under `registry/`, `npm/` or `releases/`. To require local inputs, use
`fazel build --repository_disable_download //:target`.

`module_ctx.extension_metadata` checks the root's regular and development
dependency lists against the repositories the extension declared. A name
in both lists is an error. Listing a repository does not fetch it.

Fazel reads `module_ctx.facts` from the root `MODULE.bazel.lock` without
modifying it. When `module_extension(facts_version=...)` differs from the
locked version, the extension sees an empty dictionary. An omitted version
defaults to zero. Edits to incompatible or unrelated facts reuse cached
analysis. In the [lint benchmark](benchmarks/LINT_BENCHMARKS.md#editing-unrelated-extension-facts)
this cut median rebuild time from 650 ms to 10 ms. An explicit watched
read of the lockfile still tracks the whole file.
When pins aren't known yet, `module_ctx.download` also accepts small, non-executable
GitHub release JSON files, Rust `.tar.xz.sha256` files, versioned Node.js
`SHASUMS256.txt` files and the Go release index from `go.dev`. Both module
and repository rules can fetch versioned OpenTofu `SHA256SUMS` files from
the project's GitHub releases. Fazel checks the list for duplicate entries
and verifies the ZIP against the SHA-256 selected by the rule. Fazel caches
metadata locally by URL. For offline builds, put it in the distdir
as `metadata-<hex SHA-256 of the URL>`. A fresh worker can fetch missing
manifests from their public origins and reuse a remote analysis graph if
the downloaded bytes match the graph's recorded digests.

With `bazel_dep(repo_name = None, ...)`, a version participates in selection
only when another dependency brings that module into the graph. The declaration
doesn't introduce a repository name.
When consumers permit a range of compatibility levels, Fazel tries the lowest
level that satisfies the selected graph. Dependencies can declare `flag_alias`;
Fazel doesn't accept Starlark flags on the command line yet.

Split module declarations across packages with
`include("//deps:tools.MODULE.bazel")`. Each file has its own variables.
Nested includes share the module's dependencies and registrations. Fazel
tracks the included files so worktrees can reuse analysis after reverting
an edit. Bazel 9 mode also accepts includes in modules supplied by local
paths or archive overrides and skips their `dev_dependency = True` includes.

Only the root module's overrides apply. A pinned `archive_override`
supplies the module for every direct and transitive request. Fazel
verifies the archive, applies `strip_prefix`, root patches
and `patch_cmds`, then reads the resulting `MODULE.bazel` for dependencies.
The [archive override test](integration/registry_test.go) uses upstream
`rules_fuzzing` 0.5.3 to generate a template, `rules_shell` 0.10.0 to
provide it and Skylib 1.9.2 to render the script. A fresh HTTP worker
can restore both products without any of the three archives.

A root `single_version_override` pins direct and transitive requests before
Fazel reads registry metadata. It also accepts a local `file://` registry and
root patch labels with `patch_strip`. Changes to `MODULE.bazel` in those patches
affect dependency selection. Fazel applies the complete patches and any
`patch_cmds` after the registry's own patches.

`http_archive` accepts `build_file` or `build_file_content`, then applies
local `patches` in order before running `patch_cmds`. The last `-pN` in
`patch_args` takes precedence over `patch_strip`. Fazel reads these inputs
only when the archive is needed and checks for edits on subsequent builds.

Archives support `.tar`, `.tar.gz`, `.tgz`, `.tar.xz`, `.txz` and `.zip` with regular files and
directories and `strip_prefix`. Fazel verifies SHA-256, SHA-384 or SHA-512
integrity pins while streaming the archive. Fazel skips global PAX metadata
such as the commit ID written by `git archive`. Tar archives can also contain
relative file symlinks and directory links to subtrees without symlinks
inside the stripped repository. Fazel verifies registry overlays
and applies them before the ordered, checksummed patches. It publishes
verified trees under the local cache’s `repositories/` directory. On an HTTP
analysis hit, a fresh worker skips pinned archives used only to load rules
and toolchains. It checks their declarations and registry inputs, including
patches and overlays. The worker also skips generated tools used only by
repository rules. For up to 16,384 file or directory inputs per pinned
archive, the graph records digests and modes. Directory digests cover member
names, file contents and executable bits. Both warm and fresh workers use
these digests for action lookups. On a miss, Fazel extracts the archive if
needed and verifies the bytes it stages. Runfiles,
published links and override patch commands can still require extraction.

`http_file` and `http_jar` accept hex
`sha256` or `sha256-…` integrity pins. `http_jar`
exposes the JAR as `//jar:file` and a Java import as `//jar:jar`. The default
filename is `downloaded.jar`; set `downloaded_file_name` to change it.

For gzip archives of at least 8 MiB, the Nix package includes `fazel-igzip`,
a build of ISA-L's `igzip` that rejects trailing garbage. Fazel keeps
high-expansion archives such as the Go SDK in process to avoid copying
the unpacked data through a pipe. Both paths verify the compressed archive
pin and the checksum of every gzip member.

Fazel compresses the original tar stream with Zstandard during extraction
for XZ archives of at least 2 MiB and gzip release archives of at least
8 MiB unpacked into tool subdirectories. It publishes the snapshot only
after verifying the source pin and decoder checksum. A fresh worker with
an analysis hit can restore a primary archive from this snapshot even when
the original archive is absent. It checks the snapshot against the SHA-256 in the
graph before extraction and reapplies the repository's overlays and patches.
Missing or corrupt snapshots fall back to the pinned archive. This trades
cache space and network traffic for faster decompression on fast links.

Repository rules can write files before extracting an archive into a
separate directory. For example, `data/name` and the extraction directory
`data/sdk` can share a parent. After extraction, `repository_ctx.execute` runs in a
private tree. Commands can add files and directories. Fazel rejects changes
to existing files and records the additions so fresh workers can reconstruct
the repository without rerunning the command. Files of 1 MiB or more, such
as OpenTofu provider ZIPs, get separate cache records. The graph stores
their SHA-256 digests. A worker that already has the extracted repository
can reuse the graph without reading the ZIPs.

Module extensions can write scratch files with `module_ctx.file`. Commands
can override `environment` for one invocation, or unset a variable with
`None` in Bazel 9 mode. `quiet=False` streams both output channels to
stderr while keeping them separate in the returned result.

Extension and repository rules can read source labels, including the
`node_version_from_nvmrc` tag in `rules_nodejs`. Fazel checks the file
contents before reusing a local or remote analysis result.
It tracks `getenv` lookups and file labels passed to `watch`, `read` or
repository tools. String paths under the workspace or a materialized
repository retain their logical identity, including paths assembled from
an SDK root and a tool name. An `exists` check on a missing sibling invalidates
analysis if that file appears, for example an undeclared `.npmrc`.
`path.is_dir` follows symlinks and returns `False` for missing paths.
Fazel rechecks the path type before reusing analysis or a generated
repository, so replacing a file with a directory invalidates the result.
`read` accepts `watch="auto"`, `"yes"` or `"no"`. An unwatched read
preserves earlier watches. Bazel 7 mode also watches direct `Label`
resolution even with `watch="no"`. Bazel 9 mode skips that implicit watch.

The [compatibility suite](integration/bazel_test.go) builds 16 fixtures with
both tools in separate Git worktrees. It compares paths, file types, executable
bits and exact bytes. Examples include a [JavaScript expense reporter](integration/testdata/expenses),
[Ruby site generator](integration/testdata/site), [translation compiler](integration/testdata/locales)
and [reproducible ZIP packager](integration/testdata/release).

`repository_ctx.which()` and named repository commands search absolute
directories in `FAZEL_TOOL_PATH` (or `PATH` when unset). The Nix package
includes `getent` for user lookups in repository commands and `fazel run`.
Analysis checks
the selected path and executable bytes again on reuse, including previously
missing programs. The [Aspect telemetry integration](integration/registry_test.go)
loads the upstream 0.5.2 extension with uploads disabled, declares a
`bazel_env.bzl` 0.11.1 environment and runs `//:format`. Loading this macro
uses the SHA-512-pinned `rules_coreutils` 1.0.2 archive. A separate
[integration test](integration/transitions_test.go) distinguishes a Node
toolchain type from a concrete filegroup. It builds a formatter and a
`$(NODE_PATH)` launcher using upstream Node, `chmod` and `sha256sum` toolchains.
Seventeen products across five configurations match Bazel 9.3.3, including
the SDK directory links. A fresh HTTP worker restores fourteen actions and
executes the upstream `no-cache` action. The
[environment benchmark](benchmarks/BAZEL_ENV_BENCHMARKS.md) measures the
cost of staging the official Node binary for that action.

## How cache reuse works

**Analysis.** Fazel stores the action graph using workspace-relative paths.
Worktrees with different root `MODULE.bazel` contents keep separate graphs.
For the same command, compilation mode, C++ flags and target list, Fazel checks the
transitive BUILD and `.bzl` contents, glob results and package boundaries.
An uncommitted change to a dependency can invalidate the graph.
When two worktrees differ in a dependency's BUILD file or a shared `.bzl`
file, Fazel can keep both graphs in the disk and HTTP caches. On the first
collision it uses the differing file's digest to select between them.
It follows at most three such lookups and validates the selected graph
against the checkout. Worktrees that never collide pay no extra lookup.

The cache also remembers up to three sets of watched files and extension
facts for the same build. For example, if a branch moves a tool lockfile
and updates a nested `include()`, a fresh worker can still find the graph
for the original branch.

For external dependencies, Fazel also checks the repository declarations,
registry metadata and patches, extension code, repository tool contents
and declared `repository_rule(environ = …)` values. The graph includes
generated files needed for execution. It omits analysis-only repositories
such as Gazelle's bootstrap tools and worker-local `go.env`.

`repository_ctx.repo_metadata` accepts `attrs_for_reproducibility` as
suggested pins for a future invocation. For rules that return
`repo_metadata(reproducible = True)`, Fazel can
reuse pinned downloads and generated files locally across graph changes.
It checks the rule's loaded code, attributes, label mappings, tools,
executable searches, environment, watched workspace files and the identities
of pinned or generated repositories used by the rule. An unchanged
patched npm import can survive a compiler switch without the original
tarball or another extraction on that worker. Editing the patch invalidates
the import.

Fazel caches large recursive glob results locally for pinned archives.
The key includes the complete tree recipe, so patches that introduce
a new BUILD file invalidate prior matches. Reanalysis also verifies
large generated tools in place and repairs damaged files from their
checksummed payloads.

Recursive builds and globs stop at directory prefixes in the main workspace’s
`.bazelignore` and repository-local patterns in `REPO.bazel`, such as
`ignore_directories(["**/node_modules"])`. `subpackages` can still list
an ignored package at the boundary. Editing either file invalidates affected
analysis.
Within each request, BUILD packages and configurations share the frozen
globals of each `.bzl` module. Macros use the calling package's bindings.
Repository extensions have separate evaluation environments. For `.bzl`
files of 16 KiB or more, Fazel also caches compiled bytecode locally across
requests. The key includes the file path, source digest, compiler version
and predeclared names. Identical globs across configurations
share one directory walk and one cache validation. Each Starlark caller
gets a separate mutable list.

**Execution.** An edit to a source file can reuse analysis. Fazel checks each
action's expanded command, input paths, bytes, executable bits, platform and
tool paths before reusing its output. The Nix package and dev shell set
`FAZEL_TOOL_PATH`. Without it, Fazel uses `PATH` and disables action caching.

Up to eight workers hash sources, respecting `--jobs`. Fazel retains up to
32 MiB of small source files for staging. Larger files are streamed and
checked again when an action needs a staged copy. On Linux, Fazel caches
digests of repository files over 1 MiB locally. On filesystems with reflink
support, Fazel can stage a private copy-on-write snapshot instead of streaming
those bytes again. It checks the open file's device, inode, size, modification
time and change time against the digest record before and after cloning.
Toolchains can expose thousands of optional files. For SDKs extracted by
repository rules, Fazel hashes just the files needed by requested outputs,
actions and runtime trees.

If the only input from a pinned archive is a regular file, a fresh
worker can check action keys using the digest and mode in the analysis
graph. Fazel unpacks and verifies the file on the first action miss.
Published links and runtime trees still get physical files. This cut
[Ruff's fresh-worker median](benchmarks/FRESH_WORKER_BENCHMARKS.md#pinned-executable-archives)
from 218.9 to 11.86 ms in 15 alternating pairs.

When a generated repository supplies regular files only to sandboxed
actions, Fazel can keep their bytes and modes in the analysis graph.
For the OpenTelemetry exporter this kept 880 of 6,335 generated files
and reduced the cache record from 123.2 MB to 14.6 MB. Median
[fresh-worker time](benchmarks/FRESH_WORKER_BENCHMARKS.md#opentelemetry-go-exporter)
fell from 1.765 s to 970 ms in seven alternating pairs. A worker can
stage those files directly on a miss, without recreating the module trees.

For graphs with at least 1 MiB of generated payloads, Fazel compresses
eligible files individually. It keeps the original SHA-256 and mode for
action lookup and verifies each file when a miss needs its contents.
This reduced an OpenTelemetry graph from 14.6 MB to 5.7 MB while keeping
the sources available offline. Median [warm build time](benchmarks/OTEL_BENCHMARKS.md#generated-go-sources)
fell from 66.51 to 55.35 ms and fresh HTTP builds from 596 to 562 ms.

For unmodified downloads Fazel can reuse the verified pin and mode. A fresh
worker can restore cached npm packages without fetching their tarballs. On a miss,
Fazel verifies the downloaded bytes before the action runs. Omitting
analysis-only package declarations reduced the [linked TypeScript graph](benchmarks/FRESH_WORKER_BENCHMARKS.md#pinned-package-downloads)
from 2,724,031 to 236,455 bytes.

Single-file actions stream local cache hits of 64 KiB or more through
reusable buffers. Cache writes and HTTP transfers use a 1 MiB streaming
threshold. For large single-file downloads, the client verifies the cache
record and writes the output in one pass. This reduced median
[fresh-worker latency](benchmarks/FRESH_WORKER_BENCHMARKS.md) for
double-conversion from 84.51 to 64.60 ms. An existing file can stay
in place if its mode, size and checksum match. For files of at least
1 MiB, Linux workers remember the verified digest locally. Reuse requires
the same action checksum and matching device, inode, size, mtime and
ctime for both the output and the cache record. A downstream action
can stage a private copy with a reflink when the filesystem supports it.

Linux workers also track groups of intermediate files from one action,
such as a Go archive, export data and import list. For records of at least
64 KiB, the first warm build verifies all outputs together. Subsequent
builds reuse the digests only if the record and every output still match
their verified local identities.

The HTTP server accepts records up to 4 GiB including the checksum,
verifies uploads as they arrive and publishes them atomically. Cache
format `v3` hashes the payload first
and appends the lookup key to the same hash state. Upgrade the server and
clients together. Older entries remain on disk but won't hit.

Directory outputs use one record per tree, ordered by relative path. Shared
execution streams large records into private directories while verifying
their checksums. Unpacking during the HTTP transfer reduced median
[OpenTelemetry restore time](benchmarks/FRESH_WORKER_BENCHMARKS.md#streaming-directory-downloads)
from 895 to 765 ms. Linux swaps verified trees into place atomically.
It can reuse an existing tree when the cache record and all members still
match their local metadata, including inode and change time. On a downstream
miss, Fazel can stage a private copy-on-write snapshot of a verified tree.
This cut median [OpenTelemetry edit time](benchmarks/OTEL_BENCHMARKS.md#repeated-consumer-edits)
from 435 to 246 ms on Btrfs.
If a member changed or the filesystem cannot clone it, Fazel discards the
partial snapshot and verifies a fresh copy from the cache. `Args.add_all` and
`add_joined` expand declared directory inputs into sorted file paths at
that point. Use `expand_directories = False` to pass the directory itself.
Tree callbacks can read `File.tree_relative_path` or expand the directory
explicitly. With `allow_closure = True`, a nested `def` can capture
strings, integers, booleans and `None`. The callback source, referenced
helpers and captured values all participate in the action key.
Fazel compiles these functions on action misses without loading BUILD files
or fetching the rules again.

Relative links are separate outputs. For links to an external repository
root, Fazel mirrors Bazel's directory depth under `fazel-out/.layout/` and
points the corresponding bin directory there. The link keeps its original
spelling while each checkout uses its own local repository cache.

`Args.use_param_file` lets a tool read long argument lists from a file in
the execution tree. Fazel uses Bazel's default 32 KiB command-line budget,
reserving 512 bytes per argument group. `use_always = True` forces a file
even for short lists. `shell`, `multiline` and `flag_per_line` formats also
work with `ctx.actions.write`. Only declared outputs are published.

Java compilation uses Turbine header JARs as inputs to dependent compilers.
The [Java library test](integration/java_test.go) edits a generated method
body. Only the generator, leaf compiler and leaf header action rerun.
Six actions hit cache, all 21 files match Bazel and the launcher picks up
the new implementation from the runtime JAR.

For C and C++, Fazel uses GCC dependency files to track the headers read by
each translation unit. Editing an unused header can reuse the object. Changing
the set of declared paths forces a fresh check because a new header can change
include resolution. This works with both disk and HTTP caches.

**Disk usage.** By default, actions share one fresh execution tree per build.
Inputs are staged lazily and generated files stay available to later actions.
Fazel retains these trees to keep deletion off the critical path. `fazel gc`
removes inactive execution trees, leaving analysis, action caches and
`fazel-bin/` intact. Use `fazel gc --older-than=24h` to keep recent trees,
`build --cleanup=immediate` to remove a tree at exit, or
`build --spawn_strategy=isolated` for a private directory per action.
`--stats` reports analysis, input and execution microseconds and staged file counts.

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
Genrules run without an OS sandbox. Cacheable commands
should be deterministic and use only declared inputs and pinned tools.

## Development

```sh
nix flake check                                  # Build and run compatibility checks
nix develop -c go test -count=1 -v ./...          # Run tests with verbose output
./scripts/benchmark.sh 20                         # Regenerate benchmarks/BENCHMARKS.md
./scripts/benchmark.sh --upstream 3               # Upstream projects and generators
./scripts/benchmark.sh --conversion 3             # C++ archive links, HTTP restore and a source edit
./scripts/benchmark.sh --conversion9 3            # Upstream rules_cc 0.2.30 cc_test with Bazel 9
./scripts/benchmark.sh --ccapi 3                  # rules_cc Starlark compile, archive and native link
./scripts/benchmark.sh --registry 3               # RE2 and glog with transitive dependencies
./scripts/benchmark.sh --logging 3                # glog and gflags only
./scripts/benchmark.sh --sqlite 3                 # SQLite shell and libraries from the registry
./scripts/benchmark.sh --java 3                   # Java tutorial, toolchain and launcher
./scripts/benchmark.sh --java-resources 3         # Upstream processor test and singlejar resource edits
./scripts/benchmark.sh --starlark 3               # Bazel interpreter, JUnit and processor edits
./scripts/benchmark.sh --proto 3                  # OR-Tools descriptors, C++ and GLPK schema edit
./scripts/benchmark.sh --descriptors 3            # Protobuf 36.2 Starlark rules and official protoc
./scripts/benchmark.sh --pyproto 3                # Python bindings, type stubs and a MathOpt request
./scripts/benchmark.sh --pyexec 3                 # MathOpt py_binary and py_test with rules_python
./scripts/benchmark.sh --pytool 3                 # exec-configured Python serializer and runfile edit
./scripts/benchmark.sh --go-generator 3           # Go OpenAPI generator and API source edit
./scripts/benchmark.sh --otel 3                   # Gazelle and OpenTelemetry Go OTLP/HTTP exporter
./scripts/benchmark.sh --go-oci 3                 # Cross-compiled Go binaries and multi-platform OCI index
./scripts/benchmark.sh --py-oci 3                 # Python executable, runfiles and OCI exports
./scripts/benchmark.sh --js-layer 3               # Five rules_js layers with linked Vitest
./scripts/benchmark.sh --oci 3                    # rules_img layers, manifests and OCI tarballs
./scripts/benchmark.sh --oci-index 3              # AMD64 and ARM64 OCI index, layout and tarball
./scripts/benchmark.sh --glop 3                   # OR-Tools GLOP solver and objective edit
./scripts/benchmark.sh --cpsat 3                  # OR-Tools CP-SAT solver and runner edit
./scripts/benchmark.sh --vitest 3                 # Linked Vitest, source and toolchain edits
./scripts/benchmark.sh --format 3                 # gofumpt, Ruff and OpenTofu through run //:format
./scripts/benchmark.sh --tar 3                    # Brotli sources via upstream tar.bzl and bsdtar
./scripts/benchmark.sh --typescript 3             # TypeScript 7 SDK, warm RSS and compiler change
./scripts/benchmark.sh --compiler-change 10       # Isolate the switch to 5.8.2, including CPU time
./scripts/benchmark.sh --fresh-worker 10          # HTTP restores: tar, JS, C++, lint, Protobuf and Go
./scripts/benchmark.sh --bazel-env 4              # Node SDK, formatter and upstream bazel_env launchers
./scripts/benchmark.sh --npm 3                    # Imports, lockfile translation, linking and TypeScript
./scripts/benchmark.sh --transitions 3            # C++ variants, wrapped test and split transitions
./scripts/benchmark.sh --exec 3                   # Target and exec generators
./scripts/benchmark.sh --providers 3              # Provider examples and 2,048 libraries
./scripts/benchmark.sh --licenses 3               # 4,095 licenses, JSON inventory and checksum
./scripts/benchmark.sh --venv 3                   # rules_venv Python source indexing and lint aspect
./scripts/benchmark.sh --ruff 3                   # rules_venv Ruff aspect and Python source edits
./scripts/benchmark.sh --lint 3                   # ShellCheck and Ruff aspects, SARIF and Python edits
./scripts/benchmark.sh --runtime 3                # Executables, tests, generators and Skylib wrappers
./scripts/benchmark.sh --extensions 3             # Tagged module extensions and Python tools
nix develop -c go test -run '^$' -bench '^BenchmarkMemory$' -benchtime=5x ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkGroupedOutputs$' -benchtime=9x ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkSources$' -benchtime=5x ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkDiscovery$' -benchtime=7x ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkGazelleRepository$' -benchtime=3x -timeout=20m ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkGoPackages$' -benchtime=5x -timeout=20m ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkHeaderClosure$' -benchtime=7x ./integration
nix develop -c go test -timeout=25m -run '^$' -bench '^BenchmarkCPSATAnalysis$' -benchtime=9x ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkSplitAnalysis$' -benchtime=9x ./integration
nix develop -c go test -run '^$' -bench '^BenchmarkJavaFootprint$' -benchtime=5x ./integration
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

package integration_test

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

var jsLayerProject = project{"rules_js 3.6.1 + Vitest layers", vitestProject.src, []string{"//app:layers"}, 824}

func jsLayerCheckout(t testing.TB, dir string) {
	t.Helper()
	// js_image_layer needs NodeInfo.node as an executable File.
	wrapper, err := os.ReadFile(filepath.Join(dir, "nix_tools/npm"))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{
		"nix_tools/BUILD": `load("@rules_nodejs//nodejs:toolchain.bzl", "nodejs_toolchain")
nodejs_toolchain(name="toolchain", node="bin/nodejs/node", npm="npm", visibility=["//visibility:public"])`,
		"nix_tools/bin/nodejs/node": strings.Replace(string(wrapper), "/bin/npm", "/bin/node", 1),
		"app/BUILD": `load("@aspect_rules_js//js:defs.bzl", "js_binary", "js_image_layer")
js_binary(name="service", entry_point="main.mjs", data=["sum.test.mjs", "//:node_modules/vitest"])
js_image_layer(name="layers", binary=":service", root="/opt", compression="none")`,
		"app/main.mjs": `process.argv.push("run", "--globals", "--maxWorkers=1");
await import("../node_modules/vitest/dist/cli.js");`,
		"app/sum.test.mjs": `test("sum", () => expect(13 + 29).toBe(42));`,
	})
	if err := os.Chmod(filepath.Join(dir, "nix_tools/bin/nodejs/node"), 0755); err != nil {
		t.Fatal(err)
	}
}

func editJSLayer(t testing.TB, dir string) {
	editArchiveSource(t, filepath.Join(dir, "app/main.mjs"), "--maxWorkers=1", "--maxWorkers=2")
}

// rules_js writes one unused-inputs list for the splitter itself and one
// for each tar action. Editing the entry point should leave the splitter, Node
// runtime and package layers cached, even across independent worktrees.
func TestJSImageLayer(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := jsLayerProject
	local := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	var want map[string]fingerprint
	for _, state := range []struct {
		name string
		runs int
	}{{"cold", p.actions()}, {"fresh HTTP", 0}, {"entry point edit", 2}} {
		dir := p.checkout(t)
		args := p.buildArgs()
		if state.name == "fresh HTTP" {
			local = t.TempDir()
			args = append([]string{"--remote-cache=" + remote.URL}, args...)
		} else {
			ref := p.checkout(t)
			if state.name == "entry point edit" {
				editJSLayer(t, ref)
				editJSLayer(t, dir)
			}
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
			want = p.products(t, filepath.Join(ref, "bazel-bin"))
		}
		st := s.build(t, dir, local, args...)
		if st.Hit != (state.name != "cold") || st.Hit && st.Evaluations != 0 || st.Restored+st.Executed != p.actions() || st.Executed != state.runs {
			t.Fatalf("%s: %+v", state.name, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		t.Logf("%s: %d products match Bazel: %+v", state.name, len(want), st)
		if state.name == "fresh HTTP" {
			// Run from the assembled layers without access to the checkout's
			// node_modules. The Nix shebang patch bypasses the image preamble
			// that normally sets BAZEL_BINDIR.
			root := t.TempDir()
			for _, layer := range []string{"node", "package_store_3p", "package_store_1p", "node_modules", "app"} {
				run(t, root, "tar", "-xf", filepath.Join(dir, "fazel-bin/app/layers_"+layer+".tar"))
			}
			cmd := exec.CommandContext(t.Context(), filepath.Join(root, "opt/app/service"))
			cmd.Dir = filepath.Join(root, "opt/app/service.runfiles/_main")
			cmd.Env = append(os.Environ(), "BAZEL_BINDIR=.")
			if log, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(log, []byte("sum.test.mjs")) {
				t.Fatalf("layered Vitest: %v\n%s", err, log)
			}
		}
	}
}

func BenchmarkJSLayer(b *testing.B) {
	benchmarkProjects(b, []project{jsLayerProject}, `- Reproduce with `+"`./scripts/benchmark.sh --js-layer 3`"+`. Upstream js_image_layer
  packages a js_binary, Vitest 3.2.6 and its pnpm-linked dependencies.
  The Node executable is a wrapper around Nix Node, so the layers depend
  on that store path at runtime. Compare all five uncompressed tar files,
  their mtree and unused-input lists, npm trees, links and repository mapping.
- Bazel consumes the splitter's own unused-inputs list in memory on fresh
  disk and HTTP hits. Those rows count the 823 shared outputs. Compare each
  against the cold Bazel build and all 824 Fazel outputs against that build.
- Eight jobs, pinned offline inputs and alternating tool order. Bazel runs in
  batch mode with a pre-extracted installation. Checkout and comparisons are
  untimed. HTTP workers start with empty local caches.
- The entry-point edit changes the Vitest worker count. Only the source copy
  and app archive should rerun. The benchmark checks that the app tar changes.
`)
}

// js_run_binary uses bazel_lib's map_each callback to pass --bazel-bindir
// and wraps a FilesToRunProvider with the spawn_binary toolchain.
func TestJSRunBinary(t *testing.T) {
	s := setup(t)
	p := vitestProject
	module, err := os.ReadFile(filepath.Join(os.Getenv(p.src), "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	build, err := os.ReadFile(filepath.Join(os.Getenv(p.src), "BUILD"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := p.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			// Loading rules_go constructs Labels for Gazelle's nogo analyzers.
			// Neither go_deps nor an SDK is needed for the JavaScript targets.
			"MODULE.bazel": strings.Replace(string(module), "bazel_dep(", goSDKModule+"bazel_dep(", 1),
			"BUILD":        strings.ReplaceAll(string(build), `data = [":lib",`, `data = ["//ionic/api:runtime", "//architect/datum:main_types", "//architect/composer/concept_sdk:file_runtime", ":lib",`),
			"ionic/api/BUILD.bazel": `load("@rules_go//go:def.bzl", "go_library")
load("@aspect_rules_js//js:defs.bzl", "js_library")
go_library(name="unused", srcs=["unused.go"], importpath="example.org/demo")
js_library(name="runtime", srcs=["api.js"], visibility=["//visibility:public"])`,
			"ionic/api/unused.go": "package demo\n",
			"ionic/api/api.js":    "module.exports = 'ionic';\n",
			"architect/composer/concept_sdk/BUILD": `load("@libtools//lib:transitions.bzl", "platform_transition_filegroup")
load("@aspect_rules_js//js:defs.bzl", "js_binary", "js_run_binary")
constraint_setting(name = "environment")
constraint_value(name = "worker", constraint_setting = ":environment")
platform(name = "runtime", constraint_values = ["@platforms//os:linux", "@platforms//cpu:x86_64", ":worker"])
genrule(
    name = "generate",
    outs = ["selected.txt"],
    cmd = select({
        ":worker": "echo worker $(BINDIR) > $@",
        "//conditions:default": "echo host > $@",
    }),
)
platform_transition_filegroup(name = "file_runtime_build", target_platform = ":runtime", srcs = [":generate"])
js_binary(name = "bundle", entry_point = "bundle.mjs")
js_run_binary(
    name = "file_runtime",
    tool = ":bundle",
    srcs = [":file_runtime_build"],
    outs = ["file_runtime_script_dist/file_runtime.js"],
    args = ["$(execpath :file_runtime_build)", "$(execpath :file_runtime_script_dist/file_runtime.js)"],
    visibility = ["//visibility:public"],
)`,
			"architect/composer/concept_sdk/bundle.mjs": `import {readFileSync, writeFileSync} from "node:fs";
const [src, out] = process.argv.slice(2).map(p => process.env.JS_BINARY__EXECROOT + "/" + p);
writeFileSync(out, "module.exports = " + JSON.stringify(readFileSync(src, "utf8").trim()) + ";\n");`,
			"architect/datum/BUILD": `load("@aspect_rules_js//js:defs.bzl", "js_binary", "js_library", "js_run_binary")
load("@libtools//lib:output_files.bzl", "output_files")
js_binary(name = "generator", entry_point = "generate.mjs")
js_run_binary(
    name = "generate",
    tool = ":generator",
    srcs = ["name.txt"],
    chdir = package_name(),
    args = ["name.txt", "$@"],
    outs = ["main.d.ts"],
)
js_library(name = "declarations", srcs = [":generate"])
output_files(
    name = "main_types",
    target = ":declarations",
    output_group = "types",
    paths = ["architect/datum/main.d.ts"],
    visibility = ["//visibility:public"],
)`,
			"architect/datum/name.txt": "Datum\n",
			"architect/datum/generate.mjs": `import {readFileSync, writeFileSync} from "node:fs";
const [src, out] = process.argv.slice(2);
writeFileSync(process.env.JS_BINARY__EXECROOT + "/" + out,
    "export type " + readFileSync(src, "utf8").trim() + " = string;\n");`,
			"case0.test.js": `test("api", () => expect(require("./ionic/api/api.js")).toBe("ionic"));
test("declaration", () => expect(require("node:fs").readFileSync(
    "architect/datum/main.d.ts", "utf8")).toBe("export type Datum = string;\n"));
test("runtime", () => expect(require("./architect/composer/concept_sdk/file_runtime_script_dist/file_runtime.js"))
    .toMatch(/^worker bazel-out\/k8-fastbuild-ST-/));`,
		})
		return dir
	}
	products := func(dir, prefix string) map[string]fingerprint {
		t.Helper()
		result := viteProducts(t, dir, prefix)
		dirs, err := filepath.Glob(filepath.Join(dir, prefix+"-out/k8-fastbuild-ST-*/bin"))
		if err != nil || len(dirs) != 1 {
			t.Fatalf("expected one transitioned runtime configuration, got %v: %v", dirs, err)
		}
		for name, file := range p.scan(t, dirs[0], dir) {
			result["bazel-out/"+filepath.Base(filepath.Dir(dirs[0]))+"/bin/"+name] = file
		}
		return result
	}
	oracle := checkout()
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "test", append([]string{"--jobs=8"}, p.targets...)...)...)
	want := products(oracle, "bazel")
	local := t.TempDir()
	targets := append([]string{"--repository_disable_download"}, p.targets...)
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := checkout()
		log := run(t, dir, s.binary, append([]string{"test", "--jobs=8", "--cache-dir=" + local}, targets...)...)
		for i := range p.targets {
			if !bytes.Contains(log, fmt.Appendf(nil, "case%d.test.js", i)) {
				t.Fatalf("missing Vitest case %d", i)
			}
		}
		if version != "" {
			got := products(dir, "fazel")
			compareProducts(t, want, got)
			compareProducts(t, got, want)
		}
	}
	if st := s.build(t, checkout(), local, targets...); st.Executed != 0 {
		t.Fatalf("build after test: %+v", st)
	}
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	// No tarballs, repository tools or rule archives on the HTTP worker,
	// including the patched rules_js launcher template.
	dist, empty := os.Getenv("BAZEL_DISTDIR"), t.TempDir()
	t.Setenv("BAZEL_DISTDIR", empty)
	dir, worker := checkout(), t.TempDir()
	st := s.build(t, dir, worker, append([]string{"--remote-cache=" + remote.URL}, targets...)...)
	if !st.Hit || st.Executed != 0 || st.Evaluations != 0 || st.Restored != 160 {
		t.Fatalf("fresh worker: %+v", st)
	}
	compareProducts(t, want, products(dir, "fazel"))
	t.Logf("eight tests passed in both modes, %d Bazel products matched; fresh worker: %+v", len(want), st)
	// Supply only the copy tool, generator launcher and JS bootstrap files.
	for _, tool := range []string{"coreutils-0.5.0-x86_64-unknown-linux-musl.tar.gz", "spawn_binary-linux_amd64", "rules_js-v3.6.1.tar.gz"} {
		if err := os.Symlink(filepath.Join(dist, tool), filepath.Join(empty, tool)); err != nil {
			t.Fatal(err)
		}
	}
	writeWorkspace(t, dir, map[string]string{"architect/datum/name.txt": "Edited\n"})
	st = s.build(t, dir, worker, targets...)
	data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/architect/datum/main.d.ts"))
	if err != nil || string(data) != "export type Edited = string;\n" || !st.Hit || st.Executed != 2 || st.Restored != 158 {
		t.Fatalf("generator input edit: %+v: %s: %v", st, data, err)
	}
	t.Logf("input edit: %+v", st)
}

// rules_ts generates main_types and main_transitive_typecheck as separate
// filegroups. The latter must include checks from upstream projects even
// when their declaration-only output was already materialized.
func TestTypeScriptDeclarations(t *testing.T) {
	s := setup(t)
	fixture := patchedViteFixture(t)
	checkout := func() string {
		dir := fixture()
		root, err := os.ReadFile(filepath.Join(dir, "BUILD"))
		if err != nil {
			t.Fatal(err)
		}
		first, err := os.ReadFile(filepath.Join(dir, "case0.test.js"))
		if err != nil {
			t.Fatal(err)
		}
		const config = `{"compilerOptions":{"target":"ES2022","module":"CommonJS","strict":true,"declaration":true,"emitDeclarationOnly":true,"isolatedDeclarations":true}}`
		writeWorkspace(t, dir, map[string]string{
			"BUILD": strings.ReplaceAll(string(root), `data = [":compile",`, `data = ["//architect/server/composer:main_types", "//architect/server/composer:main", "//architect/datum:main_types", "//architect/composer/concept_sdk:prepare", ":compile",`),
			// rules_ts copies assets for bundlers and rules_js copies runtime
			// data. Both register the same action for the worker entry point.
			"architect/server/composer/BUILD": `load("@aspect_rules_ts//ts:defs.bzl", "ts_project")
ts_project(name = "main", srcs = ["main.ts"], tsconfig = "tsconfig.json",
    declaration = True, emit_declaration_only = True, isolated_typecheck = True,
    assets = ["clash_worker_entry.mjs"], data = ["clash_worker_entry.mjs"],
    visibility = ["//visibility:public"])`,
			"architect/server/composer/tsconfig.json":          config,
			"architect/server/composer/main.ts":                "export const worker: string = 'clash_worker_entry.mjs';\n",
			"architect/server/composer/clash_worker_entry.mjs": "export const ready = true;\n",
			"case0.test.js": string(first) + `
test("worker entry", async () => {
    const worker = await import("./architect/server/composer/clash_worker_entry.mjs");
    expect(worker.ready).toBe(true);
});`,
			// Collect the configured source closure across real js_library and
			// ts_project rules. The same schema is reached directly and via datum.
			"architect/composer/concept_sdk/file_runtime_script/BUILD": `load("@aspect_rules_js//js:defs.bzl", "js_library")
js_library(name = "main", srcs = ["index.js"], deps = ["//architect/datum:main", "//architect/schema:base"],
    visibility = ["//visibility:public"])`,
			"architect/composer/concept_sdk/file_runtime_script/index.js": `export const name = "runtime";`,
			"architect/composer/concept_sdk/BUILD": `load(":prepare.bzl", "prepare")
prepare(name = "prepare", prepare_closure = "//architect/composer/concept_sdk/file_runtime_script:main",
    plain = "//architect/schema:base", visibility = ["//visibility:public"])`,
			"architect/composer/concept_sdk/prepare.bzl": `Closure = provider(fields = ["files"])
def _closure(target, ctx):
    children = [d[Closure].files for d in getattr(ctx.rule.attr, "deps", []) if Closure in d]
    report = ctx.actions.declare_file(ctx.label.name + ".sources")
    ctx.actions.write(report, ctx.rule.kind + ":" + ",".join([f.short_path for f in ctx.rule.files.srcs]))
    return [Closure(files = depset([report], transitive = children))]

closure = aspect(implementation = _closure, attr_aspects = ["deps", "srcs"], provides = [Closure])
def _prepare(ctx):
    if Closure in ctx.attr.plain:
        fail("aspect leaked to plain dependency")
    return [DefaultInfo(files = ctx.attr.prepare_closure[Closure].files)]
prepare = rule(implementation = _prepare, attrs = {
    "prepare_closure": attr.label(aspects = [closure]),
    "plain": attr.label(),
})`,
			// A shared execution tree can also contain the sibling projects.
			"tsconfig.json": `{"files":["src/add.ts"],"compilerOptions":{"target":"ES2022","module":"CommonJS","strict":true}}`,
			"architect/schema/BUILD": `load("@aspect_rules_ts//ts:defs.bzl", "ts_project")
ts_project(name = "base", srcs = ["base.ts"], tsconfig = "tsconfig.json", out_dir = "types",
    declaration = True, emit_declaration_only = True, isolated_typecheck = True,
    visibility = ["//visibility:public"])`,
			"architect/schema/tsconfig.json": strings.Replace(config, `"strict":true`, `"strict":true,"outDir":"types"`, 1),
			"architect/schema/base.ts":       "export const id = 42;\n",
			"architect/datum/BUILD": `load("@aspect_rules_ts//ts:defs.bzl", "ts_project")
ts_project(name = "main", srcs = ["main.ts"], tsconfig = "tsconfig.json",
    declaration = True, emit_declaration_only = True, isolated_typecheck = True,
    deps = ["//architect/schema:base"], visibility = ["//visibility:public"])`,
			"architect/datum/tsconfig.json": config,
			"architect/datum/main.ts":       "import { id } from '../schema/types/base';\nexport const datum: number = id;\n",
		})
		return dir
	}
	targets := append([]string{}, vitestProject.targets...)
	targets = append(targets, "//architect/datum:main_transitive_typecheck")
	oracle := checkout()
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "test", append([]string{"--jobs=8"}, targets...)...)...)
	want := viteProducts(t, oracle, "bazel")
	for _, name := range []string{"architect/schema/base.typecheck", "architect/datum/main.typecheck", "architect/datum/main.d.ts",
		"architect/server/composer/main.d.ts", "architect/server/composer/clash_worker_entry.mjs",
		"architect/schema/base.sources", "architect/datum/main.sources", "architect/composer/concept_sdk/file_runtime_script/main.sources"} {
		if _, ok := want[name]; !ok {
			t.Fatalf("missing Bazel output %s", name)
		}
	}
	local := t.TempDir()
	args := append([]string{"--repository_disable_download"}, targets...)
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := checkout()
		s.testVitest(t, dir, local, args)
		t.Logf("version=%q: all eight Vitest targets passed", version)
		if version != "" {
			got := viteProducts(t, dir, "fazel")
			compareProducts(t, want, got)
			compareProducts(t, got, want)
			t.Logf("%d Bazel products matched", len(want))
		}
	}
	dir := checkout()
	writeWorkspace(t, dir, map[string]string{"architect/schema/base.ts": "export const id = 'bad';\n"})
	cmd := exec.CommandContext(t.Context(), s.binary, append([]string{"test", "--verbose", "--cache-dir=" + local}, args...)...)
	cmd.Dir = dir
	log, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(log, []byte("TS2322")) {
		t.Fatalf("expected transitive type error: %v: %s", err, log)
	}
	if !bytes.Contains(log, []byte("Type-checking TypeScript project @@//architect/datum:main")) {
		t.Fatalf("missing rules_ts progress on cached analysis: %s", log)
	}
}

// Node 26.13.1 postdates the built-in rules_nodejs release table. Bazel
// reads locked facts; Fazel must also support a checkout without that lock.
func TestNodeRelease(t *testing.T) {
	s := setup(t)
	p := vitestSDKProject
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	module, err := os.ReadFile(filepath.Join(os.Getenv(p.src), "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	build, err := os.ReadFile(filepath.Join(os.Getenv(p.src), "BUILD"))
	if err != nil {
		t.Fatal(err)
	}
	const helper = "tools/typescript/vitest_lcov_merger"
	checkout := func() string {
		dir := p.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + `
node = use_extension("@rules_nodejs//nodejs:extensions.bzl", "node")
node.toolchain(node_version_from_nvmrc = "//:.nvmrc")`,
			".nvmrc": "26.13.1\n",
			"BUILD":  strings.ReplaceAll(string(build), `data = [":lib",`, `data = ["//`+helper+`", ":lib",`),
			helper + "/BUILD": `load("@aspect_rules_js//js:defs.bzl", "js_binary")
js_binary(
    name = "vitest_lcov_merger",
    entry_point = "merge.mjs",
    node_options = ["--enable-source-maps"],
    env = {"STATUS_FILES": "$(INFO_FILE) $(VERSION_FILE)"},
    visibility = ["//visibility:public"],
)`,
			helper + "/merge.mjs": `import {readFileSync} from "node:fs";
for (const file of process.argv.slice(2)) process.stdout.write(readFileSync(file));`,
		})
		return dir
	}
	oracle := checkout()
	writeWorkspace(t, oracle, map[string]string{"MODULE.bazel.lock": `{
  "lockFileVersion": 28, "registryFileHashes": {}, "selectedYankedVersions": {},
  "moduleExtensions": {}, "factsVersions": {},
  "facts": {"@@rules_nodejs+//nodejs:extensions.bzl%node": {"26.13.1": {
    "26.13.1-linux_amd64": ["node-v26.13.1-linux-x64.tar.xz", "node-v26.13.1-linux-x64", "5c063e46bab0fbc1c17cc445d7ff129cbdcd0471be6ed83b6ab864f8143bc864"]
  }}}
}`})
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
	want := p.scan(t, filepath.Join(oracle, "bazel-bin"), oracle)
	if _, ok := want[helper+"/vitest_lcov_merger_/vitest_lcov_merger"]; !ok {
		t.Fatal("missing coverage launcher")
	}
	network := os.Getenv("FAZEL_TEST_NETWORK") == "1"
	if network {
		dist, original := t.TempDir(), os.Getenv("BAZEL_DISTDIR")
		entries, err := os.ReadDir(original)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == "node-v26.13.1-linux-x64.tar.xz" || name == "metadata-"+cache.Digest([]byte("https://nodejs.org/dist/v26.13.1/SHASUMS256.txt")) {
				continue
			}
			if err := os.Symlink(filepath.Join(original, name), filepath.Join(dist, name)); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("BAZEL_DISTDIR", dist)
	}
	local := t.TempDir()
	for _, warm := range []bool{false, true} {
		if warm {
			if err := os.RemoveAll(filepath.Join(local, "repositories")); err != nil {
				t.Fatal(err)
			}
		}
		dir := checkout()
		targets := p.targets
		if !network || warm {
			targets = append([]string{"--repository_disable_download"}, targets...)
		}
		st := s.build(t, dir, local, targets...)
		if st.Hit != warm || warm && (st.Executed != 0 || st.Evaluations != 0) {
			t.Fatalf("Node 26 warm=%v: %+v", warm, st)
		}
		got := p.scan(t, filepath.Join(dir, "fazel-bin"), dir)
		compareProducts(t, want, got)
		compareProducts(t, got, want)
		t.Logf("Node 26.13.1: %d products match, %+v", len(want), st)
	}
	if !network {
		return // the official Node ELF interpreter isn't in the Nix sandbox
	}
	// A fresh worker has neither the official distribution nor its checksum
	// list. It must validate the remote graph against the public manifest
	// without loading the extensions or evaluating any BUILD files.
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	dir, worker := checkout(), t.TempDir()
	st := s.build(t, dir, worker, append([]string{"--remote-cache=" + remote.URL}, p.targets...)...)
	if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 151 {
		t.Fatalf("Node 26 fresh network worker: %+v", st)
	}
	compareProducts(t, want, p.scan(t, filepath.Join(dir, "fazel-bin"), dir))
	t.Logf("Node 26 fresh network worker: %+v", st)
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := checkout()
		writeWorkspace(t, dir, map[string]string{
			"case0.test.js": `test("SDK", () => expect(process.version).toBe("v26.13.1"));`,
		})
		log := string(run(t, dir, s.binary, append([]string{"test", "--jobs=8", "--repository_disable_download", "--cache-dir=" + local}, p.targets...)...))
		for i := range p.targets {
			if !strings.Contains(log, fmt.Sprintf("case%d.test.js", i)) {
				t.Fatalf("missing Vitest case %d: %s", i, log)
			}
		}
		t.Logf("version=%q: eight tests passed offline with Node 26.13.1", version)
	}
}

package integration_test

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

// js_run_binary uses bazel_lib's map_each callback to pass --bazel-bindir
// and wraps a FilesToRunProvider with the spawn_binary toolchain.
func TestJSRunBinary(t *testing.T) {
	s := setup(t)
	p := vitestProject
	build, err := os.ReadFile(filepath.Join(os.Getenv(p.src), "BUILD"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := p.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"BUILD": strings.ReplaceAll(string(build), `data = [":lib",`, `data = ["//architect/datum:main_types", ":lib",`),
			"architect/datum/BUILD": `load("@aspect_rules_js//js:defs.bzl", "js_binary", "js_library", "js_run_binary")
load("@libtools//lib:output_files.bzl", "output_files")
js_binary(name = "generator", entry_point = "generate.mjs")
js_run_binary(
    name = "generate",
    tool = ":generator",
    srcs = ["name.txt"],
    args = ["$(execpath name.txt)", "$@"],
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
			"case0.test.js": `test("declaration", () => expect(require("node:fs").readFileSync(
    "architect/datum/main.d.ts", "utf8")).toBe("export type Datum = string;\n"));`,
		})
		return dir
	}
	oracle := checkout()
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "test", append([]string{"--jobs=8"}, p.targets...)...)...)
	want := viteProducts(t, oracle, "bazel")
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
			got := viteProducts(t, dir, "fazel")
			compareProducts(t, want, got)
			compareProducts(t, got, want)
		}
	}
	if st := s.build(t, checkout(), local, targets...); st.Executed != 0 {
		t.Fatalf("build after test: %+v", st)
	}
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	dir, worker := checkout(), t.TempDir()
	st := s.build(t, dir, worker, append([]string{"--remote-cache=" + remote.URL}, targets...)...)
	if !st.Hit || st.Executed != 0 || st.Evaluations != 0 {
		t.Fatalf("fresh worker: %+v", st)
	}
	compareProducts(t, want, viteProducts(t, dir, "fazel"))
	t.Logf("eight tests passed in both modes, %d Bazel products matched; fresh worker: %+v", len(want), st)
	writeWorkspace(t, dir, map[string]string{"architect/datum/name.txt": "Edited\n"})
	st = s.build(t, dir, worker, targets...)
	data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/architect/datum/main.d.ts"))
	if err != nil || string(data) != "export type Edited = string;\n" || !st.Hit || st.Executed != 2 {
		t.Fatalf("generator input edit: %+v: %s: %v", st, data, err)
	}
	t.Logf("input edit: %+v", st)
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

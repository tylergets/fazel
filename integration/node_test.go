package integration_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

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

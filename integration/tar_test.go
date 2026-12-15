package integration_test

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"fazel/internal/cache"
)

var tarProject = project{"Brotli 1.1.0 source archive", "BROTLI_SRC", []string{"//:bundle"}, 3}

// Package the pinned Brotli C distribution with upstream tar.bzl. Its
// macro writes an mtree manifest from paths before bsdtar reads the bytes.
func tarCheckout(t testing.TB, dir string) {
	t.Helper()
	if err := os.CopyFS(filepath.Join(dir, "c"), os.DirFS(filepath.Join(os.Getenv(tarProject.src), "c"))); err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="tar.bzl", version="0.10.4")
bazel_dep(name="bazel_lib", version="3.7.0")
bazel_dep(name="bazel_skylib", version="1.9.2")
bazel_dep(name="platforms", version="1.1.0")
bazel_dep(name="rules_python", version="2.5.2")
bazel_dep(name="protobuf", version="36.2")
bazel_dep(name="rules_cc", version="0.2.30")
bazel_dep(name="rules_shell", version="0.10.0")
bazel_dep(name="bazel_features", version="1.55.0")
tools = use_extension("@bazel_lib//lib:extensions.bzl", "toolchains")
tools.coreutils(version="0.5.0")`,
		"BUILD": `load("@tar.bzl//tar:tar.bzl", "tar")
genrule(name="release", srcs=["VERSION"], outs=["lib/release.txt"], cmd="cat $< >$@")
tar(name="bundle", srcs=glob(["c/**/*.c", "c/**/*.h", "docs/*.txt"]) + [":release"])`,
		"VERSION":                "1.1.0\n",
		"docs/release notes.txt": "Brotli C sources\n",
	})
}

func editTar(t testing.TB, dir string) {
	writeWorkspace(t, dir, map[string]string{"docs/release notes.txt": "Updated release notes\n"})
}

// A restored graph must still be able to run tar.bzl's map_each after a
// generated tree changes, even without any of the rule archives.
func TestTarTree(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	p := project{name: "generated archive", count: 4}
	checkout := func(version string) string {
		dir := tarProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"BUILD": `load("@tar.bzl//tar:tar.bzl", "tar")
load(":tree.bzl", "tree")
tree(name="docs", src="VERSION")
tar(name="bundle", srcs=[":docs", "docs/release notes.txt"])`,
			"tree.bzl": `def _impl(ctx):
    out = ctx.actions.declare_directory("generated")
    ctx.actions.run_shell(
        inputs = [ctx.file.src], outputs = [out], use_default_shell_env = True,
        arguments = [out.path, ctx.file.src.path],
        command = """set -eu
mkdir -p "$1/sub dir"
cp "$2" "$1/sub dir/$(cat "$2").txt"
cp "$2" "$1/sub dir/version"
""",
    )
    return [DefaultInfo(files = depset([out]))]
tree = rule(implementation = _impl, attrs = {"src": attr.label(allow_single_file = True)})`,
			"VERSION": version + "\n",
		})
		return dir
	}
	dist, workerDist := os.Getenv("BAZEL_DISTDIR"), t.TempDir()
	if err := os.Symlink(filepath.Join(dist, "tar_linux_amd64"), filepath.Join(workerDist, "tar_linux_amd64")); err != nil {
		t.Fatal(err)
	}
	for i, version := range []string{"first", "second"} {
		ref, dir := checkout(version), checkout(version)
		t.Setenv("BAZEL_DISTDIR", dist)
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:bundle")...)
		bin := filepath.Join(ref, "bazel-bin")
		for _, name := range []string{"generated", "generated/sub dir"} {
			if err := os.Chmod(filepath.Join(bin, name), 0755); err != nil {
				t.Fatal(err)
			}
		}
		want := p.products(t, bin)
		if i > 0 {
			t.Setenv("BAZEL_DISTDIR", workerDist)
		}
		st := s.build(t, dir, t.TempDir(), "--remote-cache="+remote.URL, "--remote-upload", "--repository_disable_download", "//:bundle")
		if st.Hit != (i > 0) || st.Hit && st.Evaluations != 0 || st.Executed != 3 {
			t.Fatalf("%s: %+v", version, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		t.Logf("%s: %d products match Bazel: %+v", version, len(want), st)
	}
}

func TestTar(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := tarProject
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	var want map[string]fingerprint
	local := t.TempDir()
	// The worker needs the executable for action inputs, but not tar.bzl,
	// Skylib or any other archive used only to construct the action graph.
	dist, workerDist := os.Getenv("BAZEL_DISTDIR"), t.TempDir()
	if err := os.Symlink(filepath.Join(dist, "tar_linux_amd64"), filepath.Join(workerDist, "tar_linux_amd64")); err != nil {
		t.Fatal(err)
	}
	for _, state := range []struct {
		name string
		runs int
	}{{"cold", 3}, {"fresh HTTP", 0}, {"source edit", 1}} {
		dir := p.checkout(t)
		if state.name == "fresh HTTP" {
			local = t.TempDir()
		} else {
			if state.name == "source edit" {
				editTar(t, dir)
			}
			run(t, dir, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
			want = p.products(t, filepath.Join(dir, "bazel-bin"))
		}
		args := append([]string{"--remote-cache=" + remote.URL, "--remote-upload"}, p.buildArgs()...)
		if state.name != "cold" {
			t.Setenv("BAZEL_DISTDIR", workerDist)
		}
		st := s.build(t, dir, local, args...)
		t.Setenv("BAZEL_DISTDIR", dist)
		if st.Hit != (state.name != "cold") || st.Hit && st.Evaluations != 0 || st.Executed != state.runs || st.Executed+st.Restored != p.actions() {
			t.Fatalf("%s: %+v", state.name, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		t.Logf("%s: %d products match Bazel: %+v", state.name, len(want), st)
	}
}

func BenchmarkTar(b *testing.B) {
	benchmarkProjects(b, []project{tarProject}, `- [Fixture](../integration/tar_test.go): tar.bzl 0.10.4 generates the mtree
  manifest and invokes upstream bsdtar 3.8.1-3 on the Brotli C sources,
  headers, release notes and a generated version file.
- Each round starts with empty caches and a populated offline distdir.
  The warm build restores all three Fazel actions in a fresh checkout.
  Editing the release notes changes only the archive; the version and
  path-only manifest must still hit.
- Bazel 9.3.3 runs in batch mode with local execution and a pre-extracted
  installation. Tool order alternates. Timings exclude workspace setup
  and product checks.
`)
}

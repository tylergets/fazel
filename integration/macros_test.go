package integration_test

import (
	"os"
	"path/filepath"
	"testing"
)

func writeWorkspace(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for path, contents := range files {
		name := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// Exercise a source executable, explicit tool files and argument boundaries.
// The upstream Python generator instead uses an executable target with runfiles.
func TestRunAction(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"pkg/BUILD": `load(":bundle.bzl", "bundle")
bundle(name="bundle", srcs=["b", "a"], tool="write.py", prefix="prefix", out="result")`,
		"pkg/bundle.bzl": `def _impl(ctx):
    args = ctx.actions.args().add(ctx.outputs.out).add(ctx.file.prefix)
    args.add_all(ctx.files.srcs)
    ctx.actions.run(
        executable = ctx.executable.tool,
        inputs = depset(ctx.files.srcs),
        tools = [ctx.file.prefix],
        outputs = [ctx.outputs.out],
        arguments = [args, "literal $HOME *", ""],
        env = {"NOTE": "quoted value"},
    )

bundle = rule(implementation=_impl, attrs={
    "srcs": attr.label_list(allow_files=True),
    "tool": attr.label(executable=True, allow_files=True, cfg="exec"),
    "prefix": attr.label(allow_single_file=True),
    "out": attr.output(),
})`,
		"pkg/write.py": "#!" + os.Getenv("FAZEL_PYTHON") + `
import os, sys
from pathlib import Path
_, out, prefix, first, second, literal, empty = sys.argv
Path(out).write_text(repr([os.getenv("PATH"), os.environ["NOTE"], literal, empty,
                           *[Path(f).read_text() for f in (prefix, first, second)]]))
`,
		"pkg/prefix": "start", "pkg/a": "first", "pkg/b": "second",
	}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		if err := os.Chmod(filepath.Join(dir, "pkg/write.py"), 0755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	cache := t.TempDir()
	for _, prefix := range []string{"start", "changed"} {
		files["pkg/prefix"] = prefix
		want := s.bazel(t, checkout(), "//pkg:bundle")
		for _, strategy := range []string{"isolated", "local"} {
			dir := checkout()
			st := s.build(t, dir, cache, "--spawn_strategy="+strategy, "//pkg:bundle")
			if st.Executed != 1 {
				t.Fatalf("stale action for tool input %q: %+v", prefix, st)
			}
			compare(t, want, dir, "pkg")
		}
	}
}

// A single expanded argument over Linux's exec limit must run as a script.
// $0 makes Bazel's choice of script path visible in the declared product.
func TestLargeGenrule(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"bundle/BUILD": `genrule(
    name = "build",
    outs = ["index.txt"],
    cmd = "echo $$0 > $@; printf %s " + ("abcdefgh" * 18000) + " >> $@",
)`,
	}
	ref := t.TempDir()
	writeWorkspace(t, ref, files)
	want := s.bazel(t, ref, "//bundle:build")
	cache := t.TempDir()
	for _, warm := range []bool{false, true} {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		st := s.build(t, dir, cache, "//bundle:build")
		if st.Hit != warm || (warm && st.Executed != 0) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compare(t, want, dir, "bundle")
	}
}

func TestSharedMacros(t *testing.T) {
	s := setup(t)
	cache := t.TempDir()
	const build = `load("//defs:sub/rules.bzl", "bundle")
bundle(name = "build")
`
	files := map[string]string{
		"WORKSPACE":       "",
		"defs/BUILD":      "",
		"defs/config.bzl": `HEADER = "first"`,
		"defs/sub/rules.bzl": `load(":config.bzl", "HEADER")
def bundle(name):
    native.genrule(
        name = name,
        srcs = native.glob(["data/**/*.txt"], exclude = ["**/omit.txt"]),
        outs = ["header", "merged"],
        cmd = "echo %s > $(@D)/header; cat $(SRCS) > $(@D)/merged" % HEADER,
    )
`,
		"bundles/a/BUILD":             build,
		"bundles/a/data/one.txt":      "one\n",
		"bundles/b/BUILD":             build,
		"bundles/b/data/dir/two.txt":  "two\n",
		"bundles/b/data/dir/omit.txt": "ignored\n",
	}
	targets := []string{"//bundles/a:build", "//bundles/b:build"}
	for _, step := range []struct {
		path, contents string
		executed       int
	}{
		{"", "", 2},
		{"bundles/a/data/dir/three.txt", "three\n", 1},
		{"bundles/a/data/dir/BUILD", "", 0},
		{"defs/config.bzl", `HEADER = "new"`, 2},
	} {
		if step.path != "" {
			files[step.path] = step.contents
		}
		ref, dir := t.TempDir(), t.TempDir()
		writeWorkspace(t, ref, files)
		writeWorkspace(t, dir, files)
		want := s.bazel(t, ref, targets...)
		st := s.build(t, dir, cache, targets...)
		compare(t, want, dir, "bundles")
		if st.Hit || st.Executed != step.executed {
			t.Fatalf("after %q: unexpected reuse %+v", step.path, st)
		}
	}
}

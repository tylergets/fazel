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

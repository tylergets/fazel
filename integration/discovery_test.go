package integration_test

import (
	"fmt"
	"path/filepath"
	"testing"
)

// A change to .bazelignore can change a glob without changing the package
// list, then expose an entire new subtree to a recursive build.
func TestRecursiveDiscovery(t *testing.T) {
	s := setup(t)
	disk := t.TempDir()
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD.bazel": `genrule(name="list", srcs=glob(["docs/**/*.txt"]),
    outs=["files"], cmd="echo $(SRCS) > $@")
genrule(name="packages", outs=["children"], cmd="echo %s > $@" % ",".join(subpackages(include=["**"], exclude=["pkg"], allow_empty=True)))`,
		"BUILD":                    `fail("BUILD.bazel takes precedence")`,
		"docs/included.txt":        "first",
		"docs/local/second.txt":    "second",
		"docs/localized/third.txt": "third",
		"vendor/nested/BUILD":      `genrule(name="lib", outs=["result"], cmd="echo lib > $@")`,
		"pkg/BUILD":                `genrule(name="root", outs=["other"], cmd="echo other > $@")`,
		"pkg/child/BUILD":          `exports_files([])`,
	}
	for i, ignore := range []string{"# local files\nvendor\ndocs/local\n", "vendor\n", ""} {
		files[".bazelignore"] = ignore
		ref := t.TempDir()
		writeWorkspace(t, ref, files)
		p := project{name: "recursive", count: 3}
		if i == 2 {
			p.count++
		}
		want := p.products(t, s.bazel(t, ref, "//..."))
		for _, warm := range []bool{false, true} {
			dir := t.TempDir()
			writeWorkspace(t, dir, files)
			st := s.build(t, dir, disk, "//...")
			if st.Hit != warm || st.Executed+st.Restored != p.count || warm && st.Executed != 0 {
				t.Fatalf("ignore=%q warm=%v: %+v", ignore, warm, st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		}
	}
}

// The leaf directories deliberately aren't packages. A recursive target
// pattern must traverse them without evaluating a BUILD file in each one.
func BenchmarkDiscovery(b *testing.B) {
	const packages = 128
	b.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := b.TempDir()
	files := map[string]string{"WORKSPACE": ""}
	for i := range packages {
		pkg := fmt.Sprintf("services/group%02d/pkg%03d/", i%8, i)
		files[pkg+"BUILD"] = `genrule(name="index", outs=["path"], cmd="echo $@ > $@")`
		for j := range 32 {
			files[fmt.Sprintf("%sdata/%02d/input", pkg, j)] = "data"
		}
	}
	writeWorkspace(b, repo, files)
	run(b, repo, "git", "init", "-q")
	run(b, repo, "git", "add", ".")
	run(b, repo, "git", "-c", "user.email=test@example.org", "-c", "user.name=Test", "commit", "-qm", "services")
	benchmarkFootprint(b, "//...", packages, func(dir string) {
		run(b, repo, "git", "worktree", "add", "--quiet", "--detach", dir, "HEAD")
	})
}

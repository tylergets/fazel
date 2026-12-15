package integration_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// Repositories can contain whole workspaces below node_modules. A recursive
// build must prune them without evaluating their BUILD files. Globs and
// subpackages can see the boundary but must not visit its descendants.
func TestRepositoryDiscovery(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	root, disk := t.TempDir(), t.TempDir()
	files := map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="platforms", version="1.1.0")
assets = use_repo_rule("//:assets.bzl", "assets")
assets(name="assets")`,
		"assets.bzl": `def _impl(ctx):
    ctx.file("REPO.bazel", 'ignore_directories(["**/data"])')
    ctx.file("data/private.txt", "private")
    ctx.file("node_modules/public.txt", "public")
    ctx.file("BUILD", 'filegroup(name="assets", srcs=glob(["**/*.txt"]), visibility=["//visibility:public"])')
assets = repository_rule(implementation=_impl)`,
		".bazelignore": "vendor\n",
		"BUILD": `genrule(name="files", srcs=glob(["**/*.txt"]) + ["@assets"], outs=["list"],
    cmd="echo $(SRCS) > $@")
genrule(name="children", outs=["packages"],
    cmd="echo %s %s > $@" % (",".join(subpackages(include=["**"])), ",".join(glob(["apps/**"], exclude_directories=0))))`,
		"vendor/BUILD":                        `fail("vendor")`,
		"node_modules/BUILD":                  `fail("node_modules")`,
		"apps/web/node_modules/nested/BUILD":  `fail("nested package")`,
		"apps/node_modules/cache/input.txt":   "ignored",
		"apps/web/node_modules_old/input.txt": "included",
		"apps/web/dist/input.txt":             "output",
		"apps/web/data/input.txt":             "data",
		"apps/web/dist-old/BUILD":             `genrule(name="other", outs=["out"], cmd="echo other > $@")`,
	}
	p := project{name: "repository discovery", count: 3}
	for i, patterns := range []string{`"**/node_modules", "apps/*/dis?"`, `"**/node_modules/**"`, `"**/node_modules", "apps/*/dist*"`} {
		files["REPO.bazel"] = `ignore_directories([` + patterns + `])`
		if i == 2 {
			p.count--
		}
		ref := t.TempDir()
		writeWorkspace(t, ref, files)
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", "//...")...)
		want := p.products(t, filepath.Join(ref, "bazel-bin"))
		for _, warm := range []bool{false, true} {
			dir := t.TempDir()
			writeWorkspace(t, dir, files)
			st := s.build(t, dir, disk, "//...")
			if st.Hit != warm || warm && st.Executed != 0 {
				t.Fatalf("patterns=%s warm=%t: %+v", patterns, warm, st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		}
	}
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+disk, "//apps/web/dist-old:other")
	cmd.Dir = t.TempDir()
	writeWorkspace(t, cmd.Dir, files)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "no BUILD file") {
		t.Fatalf("explicit ignored target: %v %s", err, out)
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

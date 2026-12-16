package integration_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fazel/internal/cache"
)

func writeArchive(t *testing.T, dist, name string, files map[string]string, links ...[2]string) [32]byte {
	t.Helper()
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	// git archive writes the commit as global metadata, even for releases
	// extracted directly into the repository without a strip_prefix.
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header",
		PAXRecords: map[string]string{"comment": "0123456789abcdef0123456789abcdef01234567"}}); err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: link[0], Linkname: link[1], Mode: 0777}); err != nil {
			t.Fatal(err)
		}
	}
	for filename, text := range files {
		if err := tw.WriteHeader(&tar.Header{Name: filename, Mode: 0644, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, name), data.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data.Bytes())
}

func TestHTTPArchive(t *testing.T) {
	s := setup(t)
	dist, local := t.TempDir(), t.TempDir()
	files := map[string]string{
		"pkg/BUILD": `filegroup(name="files", srcs=["e2e/bzlmod/.bazelversion"] + glob(["suite/linked/**/*.bats"]),
    visibility=["//visibility:public"])`,
		"pkg/.bazelversion":                      "7.7.1\n",
		"pkg/WORKSPACE":                          `workspace(name="assets")`,
		"pkg/suite/recursive/subsuite/test.bats": "nested test\n",
	}
	for i := range 160 {
		files[fmt.Sprintf("pkg/suite/linked/case%03d/input.bats", i)] = fmt.Sprintf("case %d\n", i)
	}
	// The rules_js 3.6.1 release includes this relative link.
	link := [2]string{"pkg/e2e/bzlmod/.bazelversion", "../../.bazelversion"}
	unused := [2]string{"pkg/e2e/smoke/tools/downloader.cfg", "../../../tools/downloader.cfg"}
	// bats-core 1.10.0 includes a directory alias in its recursive suite.
	subsuite := [2]string{"pkg/suite/linked/subsuite", "../recursive/subsuite/"}
	sum := writeArchive(t, dist, "sample.tar", files, link, unused, subsuite)
	archive := "sample.tar"
	checkout := func(digest [32]byte) string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": fmt.Sprintf(`workspace(name="demo")
load("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")
http_archive(name="assets", urls=["https://example.invalid/%s"], strip_prefix="pkg/", sha256="%x",
    patches=["//:version.patch"])`, archive, digest),
			"version.patch": "--- .bazelversion\n+++ .bazelversion\n@@ -1 +1 @@\n-7.7.1\n+7.7.2\n",
			"suffix":        "",
			"BUILD":         `genrule(name="read",srcs=["@assets//:files","suffix"],outs=["result"],cmd="cat $(SRCS) > $@")`,
		})
		return dir
	}
	p := project{name: "archive", count: 1}
	ref := s.bazel(t, checkout(sum), "--distdir="+dist, "//:read")
	want := p.products(t, ref)
	t.Setenv("BAZEL_DISTDIR", dist)
	runBuild := func(digest [32]byte, messages ...string) {
		t.Helper()
		dir := checkout(digest)
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--jobs=2", "--cache-dir="+local, "//:read")
		cmd.Dir = dir
		log, err := cmd.CombinedOutput()
		for _, message := range messages {
			if err != nil && bytes.Contains(log, []byte(message)) {
				return
			}
		}
		t.Fatalf("want one of %v: %v %s", messages, err, log)
	}
	files["pkg/../escape"] = "unexpected"
	bad := writeArchive(t, dist, "sample.tar", files)
	runBuild(sum, "SHA-256 mismatch")
	runBuild(bad, "invalid archive member")
	delete(files, "pkg/../escape")
	for _, dest := range []string{"../../../outside", "/etc/passwd", ".bazelversion", ".."} {
		bad := writeArchive(t, dist, "sample.tar", files, [2]string{link[0], dest})
		runBuild(bad, "invalid archive link")
	}
	sum = writeArchive(t, dist, "sample.tar", files, link, unused, subsuite)
	dir := checkout(sum)
	s.build(t, dir, local, "//:read")
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	// Force a new graph without changing the archive.
	editArchiveSource(t, filepath.Join(dir, "BUILD"), "genrule(", "# reload\ngenrule(")
	if st := s.build(t, dir, local, "//:read"); st.Hit || st.Restored != 1 {
		t.Fatalf("archive reanalysis: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	// A damaged extraction must never become a new source of truth. An
	// action hit needs no staged input, but a real miss must verify it.
	versions, err := filepath.Glob(filepath.Join(local, "repositories/*/.bazelversion"))
	if err != nil || len(versions) != 1 {
		t.Fatalf("expected one published archive: %v %v", versions, err)
	}
	if err := os.Chmod(versions[0], 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(versions[0], []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if st := s.build(t, dir, local, "//:read"); !st.Hit || st.Restored != 1 {
		t.Fatalf("pinned action no longer reusable: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	writeWorkspace(t, dir, map[string]string{"suffix": "edited\n"})
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:read")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(".bazelversion changed during the build")) {
		t.Fatalf("expected staged archive verification failure: %v %s", err, log)
	}

	// The archive pin and recursive glob are identical, but a patch now
	// introduces a package boundary that excludes one of the inputs.
	patched := checkout(sum)
	editArchiveSource(t, filepath.Join(patched, "WORKSPACE"), `"//:version.patch"`, `"//:version.patch", "//:boundary.patch"`)
	writeWorkspace(t, patched, map[string]string{"boundary.patch": `diff --git suite/linked/case027/BUILD suite/linked/case027/BUILD
new file mode 100644
--- /dev/null
+++ suite/linked/case027/BUILD
@@ -0,0 +1 @@
+exports_files(["input.bats"])
`})
	ref = s.bazel(t, patched, "--distdir="+dist, "//:read")
	if st := s.build(t, patched, local, "//:read"); st.Hit || st.Executed != 1 {
		t.Fatalf("new package boundary: %+v", st)
	}
	compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(patched, "fazel-bin")))

	// An intact tar end marker and a matching archive digest must not
	// hide a corrupt gzip trailer, even when decompressing ahead of tar.
	writeArchive(t, dist, archive, files, link)
	raw, err := os.ReadFile(filepath.Join(dist, archive))
	if err != nil {
		t.Fatal(err)
	}
	archive = "sample.tar.gz"
	checkCRC := func(data []byte) {
		t.Helper()
		data[len(data)-8] ^= 1
		if err := os.WriteFile(filepath.Join(dist, archive), data, 0644); err != nil {
			t.Fatal(err)
		}
		runBuild(sha256.Sum256(data), "gzip: invalid checksum", "igzip sample.tar.gz: exit status")
		data[len(data)-8] ^= 1
	}
	for _, padding := range []int{1 << 20, 8 << 20} {
		var compressed bytes.Buffer
		gz, err := gzip.NewWriterLevel(&compressed, gzip.NoCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gz.Write(raw); err != nil {
			t.Fatal(err)
		}
		// Pad after tar EOF so even a decoder that withholds its final
		// block on a CRC error delivers the complete set of files.
		if _, err := gz.Write(make([]byte, padding)); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		data := compressed.Bytes()
		checkCRC(data)
		if padding == 8<<20 {
			// Stock igzip ignores trailing garbage. Copy the real footer so
			// the size hint still selects the accelerated decoder.
			junk := append(data, "junk"...)
			junk = append(junk, data[len(data)-4:]...)
			if err := os.WriteFile(filepath.Join(dist, archive), junk, 0644); err != nil {
				t.Fatal(err)
			}
			runBuild(sha256.Sum256(junk), "unexpected EOF", "igzip sample.tar.gz: exit status")

			// Another complete gzip member is valid after the tar EOF.
			gz.Reset(&compressed)
			if _, err := gz.Write(make([]byte, 512)); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dist, archive), compressed.Bytes(), 0644); err != nil {
				t.Fatal(err)
			}
			s.build(t, checkout(sha256.Sum256(compressed.Bytes())), local, "--jobs=2", "//:read")
			checkCRC(compressed.Bytes())
		}
	}
}

// The SARIF toolchain loads http_jar without calling it. Exercise the
// formatter extension that actually consumes the rule, plus a direct
// import with a custom filename and SRI instead of a hex digest.
func TestHTTPJar(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	t.Setenv("DO_NOT_TRACK", "1")
	checkout := func() string {
		dir := vitestProject.checkout(t)
		module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
		if err != nil {
			t.Fatal(err)
		}
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + "\n" + lintModules + `
bazel_dep(name = "rules_java", version = "9.3.0")
fmt = use_extension("@aspect_rules_lint//format:extensions.bzl", "tools")
fmt.google_java_format()
fmt.ktfmt()
use_repo(fmt, "google-java-format")
jar = use_repo_rule("@bazel_tools//tools/build_defs/repo:http.bzl", "http_jar")
jar(name = "custom", downloaded_file_name = "formatter.jar",
    integrity = "sha256-MwaLu9zhCZmC7BFx9eICiY6zXykZz0hhQeQ5/G46QgM=",
    urls = [
        "https://example.invalid/google-java-format-1.17.0-all-deps.jar",
        "https://github.com/google/google-java-format/releases/download/v1.17.0/google-java-format-1.17.0-all-deps.jar",
    ])
`,
			"BUILD": `genrule(name = "formatters", srcs = ["@google-java-format//jar:file", "@custom//jar:file", "input"],
    outs = ["jars.txt"], cmd = "sha256sum $(SRCS) > $@")`,
			"input": "original",
		})
		return dir
	}
	const target = "//:formatters"
	ref := checkout()
	args := bazel9Args(t.TempDir(), "build", target)
	run(t, ref, os.Getenv("BAZEL_9"), args...)
	p := project{name: "Google Java Format", count: 1}
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	local := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	for _, worker := range []string{local, t.TempDir()} {
		dir := checkout()
		st := s.build(t, dir, worker, "--repository_disable_download", "--remote-cache="+remote.URL, target)
		if worker != local && (!st.Hit || st.Restored != 1) {
			t.Fatalf("offline worker: %+v", st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		if worker == local {
			continue
		}
		// The first miss on this worker must verify the staged downloads
		// even though analysis and the original genrule were cache hits.
		for _, root := range []string{ref, dir} {
			writeWorkspace(t, root, map[string]string{"input": "edited"})
		}
		t.Run("bad jar on first miss", func(t *testing.T) {
			const jar = "google-java-format-1.17.0-all-deps.jar"
			omitDistFiles(t, jar, "")
			writeWorkspace(t, os.Getenv("BAZEL_DISTDIR"), map[string]string{jar: "broken"})
			cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+worker, "--repository_disable_download", target)
			cmd.Dir = dir
			if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(jar)) {
				t.Fatalf("expected corrupt JAR rejection: %v %s", err, log)
			}
		})
		run(t, ref, os.Getenv("BAZEL_9"), args...)
		flags := []string{"--repository_disable_download", target}
		if os.Getenv("FAZEL_TEST_NETWORK") == "1" {
			// The fresh worker has only the remote graph. It must retain
			// the public mirror to stage the custom JAR on an action miss.
			omitDistFiles(t, "google-java-format-1.17.0-all-deps.jar", "")
			flags = []string{target}
		}
		if st := s.build(t, dir, worker, flags...); !st.Hit || st.Executed != 1 {
			t.Fatalf("first successful JAR use: %+v", st)
		}
		compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

const formatterLock = `{"gofumpt":{"binaries":[
  {"kind":"file","os":"linux","cpu":"x86_64","url":"https://github.com/mvdan/gofumpt/releases/download/v0.12.0/gofumpt_v0.12.0_linux_amd64","sha256":"3bc4fcad497439918f5f56d4987de4709a99da0a355e6bec13a7278532b01d38"}
]}, "ruff":{"binaries":[
  {"kind":"archive","os":"linux","cpu":"x86_64","url":"https://github.com/astral-sh/ruff/releases/download/0.17.6/ruff-x86_64-unknown-linux-musl.tar.gz","sha256":"3c8d5a4264558df8b1587ce32409b658069b6a1ef5bfe4d279431eb1db62a183","file":"ruff-x86_64-unknown-linux-musl/ruff"}
]}}`

var lintProject = project{"ShellCheck 0.11.0 and Ruff 0.17.6", "LINT_SRC", []string{"//:lint"}, 12}

func lintWorkspace(t testing.TB) {
	t.Helper()
	t.Setenv("DO_NOT_TRACK", "1")
	src := vitestProject.checkout(t)
	module, err := os.ReadFile(filepath.Join(src, "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, src, map[string]string{
		"MODULE.bazel": string(module) + "\n" + lintModules + `bazel_dep(name = "rules_shell", version = "0.10.0")
bazel_dep(name = "rules_java", version = "9.3.0")
mt = use_extension("@rules_multitool//multitool:extension.bzl", "multitool")
mt.hub(hub_name = "project_tools", lockfile = "//:multitool.lock.json")
use_repo(mt, "multitool", "project_tools")
register_toolchains("@project_tools//toolchains:all")
`,
		"multitool.lock.json": formatterLock,
		"lint.bzl": `load("@aspect_rules_lint//lint:shellcheck.bzl", "lint_shellcheck_aspect")
load("@aspect_rules_lint//lint:ruff.bzl", "lint_ruff_aspect")
shellcheck = lint_shellcheck_aspect(
    binary = Label("@aspect_rules_lint//lint:shellcheck_bin"),
    config = Label("//:.shellcheckrc"),
)
ruff = lint_ruff_aspect(
    binary = Label("@project_tools//tools/ruff"),
    configs = [Label("//:ruff.toml")],
    args = ["--no-cache"],
)
def _reports(ctx):
    files = []
    for dep in [ctx.attr.sh, ctx.attr.py]:
        groups = dep[OutputGroupInfo]
        files.extend([groups.rules_lint_human, groups.rules_lint_machine])
    return [DefaultInfo(files = depset(transitive = files))]
reports = rule(implementation = _reports, attrs = {
    "sh": attr.label(aspects = [shellcheck]),
    "py": attr.label(aspects = [ruff]),
})`,
		"BUILD": `load("@rules_shell//shell:sh_library.bzl", "sh_library")
load(":lint.bzl", "reports")
exports_files([".shellcheckrc", "ruff.toml", "multitool.lock.json"])
sh_library(name = "scripts", srcs = ["script.sh"])
filegroup(name = "python", srcs = ["worker.py"], tags = ["lint-with-ruff"])
reports(name = "lint", sh = ":scripts", py = ":python")`,
		"worker.py":     "print(missing_name)\n",
		"ruff.toml":     "[lint]\nselect = ['F821']\n",
		"script.sh":     "#!/bin/bash\necho $1\n",
		".shellcheckrc": "shell=bash\n",
	})
	t.Setenv(lintProject.src, src)
}

func editLint(t testing.TB, dir string) {
	writeWorkspace(t, dir, map[string]string{"worker.py": "print(42)\n"})
}

func BenchmarkLint(b *testing.B) {
	lintWorkspace(b)
	benchmarkProjects(b, []project{lintProject}, `- Reproduce with `+"`./scripts/benchmark.sh --lint 3`"+`. The [fixture](../integration/registry_test.go)
  applies the upstream aspect_rules_lint 2.9.1 aspects to a shell library
  and a tagged Python filegroup. Two rules_multitool hubs select the tools.
  The Ruff patcher also resolves diff.bzl's private diffutils toolchain.
- Compare the two tool symlinks and the human diagnostics, machine reports,
  exit codes and SARIF for each language. Bazel creates the links internally
  and caches six processes. Fazel caches all eight actions.
- Fixing F821 in worker.py reruns two Ruff invocations and SARIF conversion.
  The shell source still triggers SC2086.
- Eight jobs, local execution, offline inputs, alternating tool order and
  a pre-extracted Bazel 9.3.3 in batch mode. The same checkout and edit
  reuse the cold build's caches. The fresh checkout shares disk caches;
  the fresh worker starts with empty disk caches and a primed HTTP server.
  Setup, cache seeding and product checks are untimed.
`)
}

// Include extraction of the large toolchain archives encountered while
// resolving the upstream lint aspects. Each run has an empty disk cache.
func BenchmarkLintCold(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	lintWorkspace(b)
	p := lintProject
	ref := p.checkout(b)
	run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", p.targets...)...)
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	var wallTimes = map[string][]time.Duration{}
	benchmarkAnalysis(b, s, func(tool suite, _ int) int64 {
		dir, local := p.checkout(b), b.TempDir()
		start := time.Now()
		st := tool.build(b, dir, local, p.buildArgs()...)
		wall := time.Since(start)
		if st.Hit || st.Executed != p.actions() || st.Restored != 0 {
			b.Fatalf("expected a cold lint build: %+v", st)
		}
		compareProducts(b, want, p.productsWithCache(b, filepath.Join(dir, "fazel-bin"), local))
		name := "fazel"
		if tool.binary != s.binary {
			name = "baseline"
		}
		wallTimes[name] = append(wallTimes[name], wall)
		b.Logf("%s: %s, %d products, %+v", name, wall, len(want), st)
		return st.Analysis
	})
	for name, times := range wallTimes {
		b.ReportMetric(medianSeconds(times)*1000, name+"-wall-ms")
	}
}

func BenchmarkLintLockEdits(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	lintWorkspace(b)
	p := lintProject
	ref := p.checkout(b)
	run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", p.targets...)...)
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	const name = "MODULE.bazel.lock"
	data, err := os.ReadFile(filepath.Join(ref, name))
	if err != nil {
		b.Fatal(err)
	}
	var lock map[string]any
	if err := json.Unmarshal(data, &lock); err != nil {
		b.Fatal(err)
	}
	// Preserve Bazel's actual registry and extension records. Only change
	// facts for an extension outside the lint dependency graph.
	edit := func(dir string, i int) {
		lock["facts"].(map[string]any)["//:other.bzl%other"] = map[string]int{"version": i}
		raw, err := json.Marshal(lock)
		if err != nil {
			b.Fatal(err)
		}
		writeWorkspace(b, dir, map[string]string{name: string(raw)})
	}
	edit(os.Getenv(p.src), 0)
	s.benchmarkEdits(b, p, want, 0, edit)
}

// Two worktrees share an output cache but configure Ruff differently in
// lint.bzl. After priming, alternate fresh copies of each tree. The BUILD
// and MODULE files, targets, lockfile and tool versions are identical.
func BenchmarkLintWorktrees(b *testing.B) {
	benchmarkLintWorktrees(b, false)
}

// The second branch also moves the rules_multitool lockfile. The root
// MODULE stays identical; an included module fragment selects the label.
func BenchmarkLintWatchSets(b *testing.B) {
	benchmarkLintWorktrees(b, true)
}

func benchmarkLintWorktrees(b *testing.B, moveLock bool) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	lintWorkspace(b)
	p := lintProject
	args := p.buildArgs()
	checkout := func(i int) string {
		dir := p.checkout(b)
		if moveLock {
			module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
			if err != nil {
				b.Fatal(err)
			}
			const start = `mt = use_extension("@rules_multitool//multitool:extension.bzl", "multitool")`
			root, tools, ok := strings.Cut(string(module), start)
			if !ok {
				b.Fatal("missing multitool extension")
			}
			if i == 1 {
				tools = strings.Replace(tools, "//:multitool.lock.json", "//tools:multitool.lock.json", 1)
				writeWorkspace(b, dir, map[string]string{"tools/BUILD": `exports_files(["multitool.lock.json"])`})
				if err := os.Rename(filepath.Join(dir, "multitool.lock.json"), filepath.Join(dir, "tools/multitool.lock.json")); err != nil {
					b.Fatal(err)
				}
			}
			writeWorkspace(b, dir, map[string]string{
				"MODULE.bazel":       root + `include("//:tools.MODULE.bazel")`,
				"tools.MODULE.bazel": start + tools,
			})
		}
		if i == 1 {
			editArchiveSource(b, filepath.Join(dir, "lint.bzl"), `args = ["--no-cache"]`, `args = ["--no-cache", "--ignore=F821"]`)
		}
		return dir
	}
	var want [2]map[string]fingerprint
	for i := range want {
		dir := checkout(i)
		run(b, dir, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", p.targets...)...)
		want[i] = p.products(b, filepath.Join(dir, "bazel-bin"))
	}
	const code = "python.AspectRulesLintRuff.out.exit_code"
	if want[0][code].hash != sha256.Sum256([]byte("1\n")) || want[1][code].hash != sha256.Sum256([]byte("0\n")) {
		b.Fatal("expected different Ruff results")
	}
	disks := map[string]string{}
	for _, binary := range []string{s.binary, os.Getenv("FAZEL_BENCHMARK_BASELINE")} {
		if binary == "" {
			continue
		}
		disks[binary] = b.TempDir()
		for i := range want {
			dir := checkout(i)
			suite{binary: binary}.build(b, dir, disks[binary], args...)
			compareProducts(b, want[i], p.productsWithCache(b, filepath.Join(dir, "fazel-bin"), disks[binary]))
		}
	}
	samples := buildSamples{}
	next := map[string]int{}
	benchmarkAnalysis(b, s, func(tool suite, _ int) int64 {
		i := next[tool.binary]
		next[tool.binary] = 1 - i
		dir, disk := checkout(i), disks[tool.binary]
		start := time.Now()
		st := tool.build(b, dir, disk, args...)
		wall := time.Since(start)
		name := "fazel"
		if tool.binary != s.binary {
			name = "baseline"
		}
		if name == "fazel" && (!st.Hit || st.Evaluations != 0) || st.Executed != 0 || st.Restored != p.actions() {
			b.Fatalf("%s variant %d: %+v", name, i, st)
		}
		compareProducts(b, want[i], p.productsWithCache(b, filepath.Join(dir, "fazel-bin"), disk))
		samples.record(b, name, wall, st, len(want[i]))
		return st.Analysis
	})
	samples.report(b)
}

func TestShellCheckAspect(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	lintWorkspace(t)
	p := lintProject
	p.targets = p.buildArgs()
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		t.Helper()
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", "//:lint")...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	for _, path := range []string{ref, dir} {
		writeWorkspace(t, path, map[string]string{".shellcheckrc": "shell=bash\ndisable=SC2086\n"})
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 3 || st.Restored != p.actions()-3 {
		t.Fatalf("ShellCheck config edit: %+v", st)
	}
	changed := build()
	const code = "scripts.AspectRulesLintShellCheck.out.exit_code"
	if want[code].hash != sha256.Sum256([]byte("1\n")) || changed[code].hash != sha256.Sum256([]byte("0\n")) {
		t.Fatalf("expected SC2086 before disabling it: %v -> %v", want[code], changed[code])
	}
	compareProducts(t, changed, p.productsWithCache(t, filepath.Join(dir, "fazel-bin"), local))
	for _, path := range []string{ref, dir} {
		editLint(t, path)
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 3 || st.Restored != p.actions()-3 {
		t.Fatalf("Ruff source edit: %+v", st)
	}
	fixed := build()
	const pyCode = "python.AspectRulesLintRuff.out.exit_code"
	if changed[pyCode].hash != sha256.Sum256([]byte("1\n")) || fixed[pyCode].hash != sha256.Sum256([]byte("0\n")) {
		t.Fatalf("expected F821 before fixing worker.py: %v -> %v", changed[pyCode], fixed[pyCode])
	}
	compareProducts(t, fixed, p.productsWithCache(t, filepath.Join(dir, "fazel-bin"), local))
}

func TestRuleExecutionConstraints(t *testing.T) {
	s := setup(t)
	dir, local := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `bazel_dep(name="platforms", version="1.1.0")`,
		"defs.bzl": `def _impl(ctx):
    return []
HOST = Label("@platforms//cpu:x86_64")
linux = rule(implementation=_impl, exec_compatible_with=("@platforms//os:linux",))
windows = rule(implementation=_impl, exec_compatible_with=["@platforms//os:windows"])
cross = rule(implementation=_impl, exec_groups={"link": exec_group(exec_compatible_with=("@platforms//cpu:aarch64",))})
def _misnamed(ctx):
    ctx.actions.run(outputs=[ctx.outputs.out], executable="/bin/false", exec_group="compile")
misnamed = rule(implementation=_misnamed, attrs={"out": attr.output()}, exec_groups={"link": exec_group()})`,
		"BUILD": `load(":defs.bzl", "HOST", "cross", "linux", "misnamed", "windows")
linux(name="host", exec_compatible_with=[HOST])
linux(name="wrong_cpu", exec_compatible_with=[":other_cpu"])
alias(name="other_cpu", actual="@platforms//cpu:aarch64")
cross(name="wrong_group_cpu")
misnamed(name="unknown_group", out="ignored")
windows(name="wrong_os", exec_compatible_with=["@platforms//cpu:x86_64"])`,
		// Label objects work on targets but not on declarations.
		"bad_rule/BUILD": `load(":defs.bzl", "bad")
bad(name="bad")`,
		"bad_rule/defs.bzl": `def _impl(ctx):
    return []
bad = rule(implementation=_impl, exec_compatible_with=[Label("@platforms//os:linux")])`,
		"bad_group/BUILD": `load(":defs.bzl", "group")
filegroup(name="bad")`,
		"bad_group/defs.bzl": `group = exec_group(exec_compatible_with=[Label("@platforms//os:linux")])`,
	})
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		s.build(t, dir, local, "//:host")
		for target, message := range map[string]string{
			"//:wrong_cpu":       "incompatible rule constraints",
			"//:wrong_os":        "incompatible rule constraints",
			"//:wrong_group_cpu": `execution group "link" has incompatible rule constraints`,
			"//:unknown_group":   `unknown execution group "compile"`,
			"//bad_rule:bad":     "got element of type Label, want string",
			"//bad_group:bad":    "got element of type Label, want string",
		} {
			cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, target)
			cmd.Dir = dir
			if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(message)) {
				t.Fatalf("%s: %s: %v", target, log, err)
			}
		}
	}
}

// Keep Buildifier after Protobuf and rules_python in registration order.
// Loading their toolchains must not build unrelated tool implementations.
func TestBuildifier(t *testing.T) {
	s := setup(t)
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + `
bazel_dep(name = "buildifier_prebuilt", version = "10.3.0.1")
single_version_override(module_name = "buildifier_prebuilt", patches = ["//:runner.patch"], patch_strip = 1)`,
			"runner.patch": `--- a/runner.bash.template
+++ b/runner.bash.template
@@ -1 +1 @@
-#!/usr/bin/env bash
+#!` + os.Getenv("BAZEL_SH") + "\n",
			"BUILD": `load("@buildifier_prebuilt//:rules.bzl", "buildifier")
load("@npm//:defs.bzl", "npm_link_all_packages")
exports_files(["bash.patch", "runner.patch", "pnpm-lock.yaml", "pnpm-workspace.yaml", "package.json"])
npm_link_all_packages()
buildifier(name = "format", exclude_patterns = ["./BUILD", "./MODULE.bazel", "./tools/*"])`,
			"fix.bzl": "X=[1,2,3]\n",
		})
		return dir
	}
	ref := checkout()
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "run", "//:format")...)
	want, err := os.ReadFile(filepath.Join(ref, "fix.bzl"))
	if err != nil || string(want) != "X = [1, 2, 3]\n" {
		t.Fatalf("Bazel Buildifier: %q: %v", want, err)
	}
	p := project{name: "Buildifier", count: 1}
	products := p.products(t, filepath.Join(ref, "bazel-bin"))
	local := t.TempDir()
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		for _, warm := range []bool{false, true} {
			dir := checkout()
			log := run(t, dir, s.binary, "run", "--repository_disable_download", "--stats", "--cache-dir="+local, "//:format")
			var st stats
			if err := json.Unmarshal(log, &st); err != nil || st.Hit != warm || st.Restored != p.expectedHits(warm) {
				t.Fatalf("warm=%v: %s: %v", warm, log, err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "fix.bzl")); err != nil || !bytes.Equal(data, want) {
				t.Fatalf("Fazel Buildifier: %q: %v", data, err)
			}
			if version != "" {
				compareProducts(t, products, p.products(t, filepath.Join(dir, "fazel-bin")))
			}
		}
	}
}

const tfExtension = `
bazel_dep(name = "rules_tf", version = "0.0.10")
single_version_override(module_name = "rules_tf", patches = ["//:tf.patch"], patch_strip = 1)
tf = use_extension("@rules_tf//tf:extensions.bzl", "tf_repositories")
`
const tfToolchains = `
use_repo(tf, "tf_toolchains")
register_toolchains("@tf_toolchains//:all")
`
const tfRegistration = tfExtension + `tf.download(version = "1.9.5", mirror = {"random": "hashicorp/random:3.3.2"})` + tfToolchains
const tofuRegistration = tfExtension + `tf.download(version = "1.11.6", use_tofu = True, mirror = {})` + tfToolchains

// The second hunk has more leading than trailing context, but is not at
// EOF. GNU patch --fuzz=0 rejects this even though every line matches.
const tfPatch = `diff --git a/tf/def.bzl b/tf/def.bzl
--- a/tf/def.bzl
+++ b/tf/def.bzl
@@ -26,2 +26,3 @@ def tf_module(name,
               tags = [],
+              validation_tags = None,
               skip_validation = False):
@@ -94,2 +95,2 @@ def tf_module(name,
             size = size,
-            tags = tags,
+            tags = tags if validation_tags == None else validation_tags,`

// Toolchain registration loads LLVM and rules_cc. The unrelated TypeScript
// version select in this same package must not fetch the compiler.
func formatterFixture(t testing.TB) func() string {
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("ASPECT_TOOLS_TELEMETRY_ENDPOINT", "")
	return func() string {
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"tf.patch": tfPatch,
			"MODULE.bazel": string(module) + tofuRegistration + `
bazel_dep(name = "rules_shell", version = "0.10.0")
bazel_dep(name = "llvm", version = "0.8.27")
bazel_dep(name = "rules_cc", version = "0.2.30")
register_toolchains("@llvm//toolchain:all")
bazel_dep(name = "buildifier_prebuilt", version = "10.3.0.1")
bazel_dep(name = "rules_multitool", version = "1.11.1")
mt = use_extension("@rules_multitool//multitool:extension.bzl", "multitool", dev_dependency = True)
mt.hub(lockfile = "//:multitool.lock.json")
use_repo(mt, "multitool")
bazel_dep(name = "aspect_rules_ts", version = "3.9.2", dev_dependency = True)
bazel_dep(name = "aspect_tools_telemetry", version = "0.5.2")
ts = use_extension("@aspect_rules_ts//ts:extensions.bzl", "ext", dev_dependency = True)
ts.deps(ts_version_from = "//:ts-version.json")
use_repo(ts, "npm_typescript")`,
			"formatter.bzl": `def _tool(ctx):
    tool = ctx.attr.tool
    info = tool[DefaultInfo]
    exe = info.files_to_run.executable
    if not exe:
        fail("formatter tool %s has no executable" % tool.label)
    return [DefaultInfo(files = depset([exe]), runfiles = info.default_runfiles)]

formatter_tool = rule(implementation = _tool, attrs = {"tool": attr.label(allow_files = True, cfg = "exec")})`,
			"BUILD": `load("@rules_shell//shell:sh_binary.bzl", "sh_binary")
load(":formatter.bzl", "formatter_tool")
load("@npm//:defs.bzl", "npm_link_all_packages")
load("@aspect_rules_ts//ts:defs.bzl", "ts_project")
exports_files(["bash.patch", "tf.patch", "multitool.lock.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "package.json"])
npm_link_all_packages()
ts_project(name = "compile", srcs = ["src/add.ts"], tsconfig = "tsconfig.json", transpiler = "tsc")
formatter_tool(name = "tofu", tool = "@tf_toolchains//:tofu")
sh_binary(
    name = "format",
    srcs = ["format.sh"],
    deps = ["@bazel_tools//tools/bash/runfiles"],
    args = ["$(rlocationpath @multitool//tools/gofumpt)", "$(rlocationpath @multitool//tools/ruff)", "$(rlocationpath :tofu)"],
    data = ["@multitool//tools/gofumpt", "@multitool//tools/ruff", ":tofu"],
)`,
			"multitool.lock.json": formatterLock,
			"ts-version.json":     `{"devDependencies":{"typescript":"7.0.2"}}`,
			"tsconfig.json":       `{"compilerOptions":{"target":"ES2022"}}`,
			"src/add.ts":          "export const add = (a: number, b: number) => a + b;\n",
			"format.sh": "#!" + os.Getenv("BAZEL_SH") + `
set -eu
source "${RUNFILES_DIR:-$0.runfiles}/bazel_tools/tools/bash/runfiles/runfiles.bash"
"$(rlocation "$3")" fmt -write=true -list=false "$BUILD_WORKSPACE_DIRECTORY/fix.tf"
"$(rlocation "$2")" format --quiet --isolated --no-cache "$BUILD_WORKSPACE_DIRECTORY/fix.py"
exec "$(rlocation "$1")" -w "$BUILD_WORKSPACE_DIRECTORY/fix.go"
`,
		})
		if err := os.Chmod(filepath.Join(dir, "format.sh"), 0755); err != nil {
			t.Fatal(err)
		}
		formatterInputs(t, dir, 42)
		return dir
	}
}

func formatterInputs(t testing.TB, dir string, value int) {
	writeWorkspace(t, dir, map[string]string{
		"fix.go": fmt.Sprintf("package demo\nfunc f()int{return %d}\n", value),
		"fix.py": "values=[1,2,  3]\n",
		"fix.tf": "locals {\n values=[1,2,3]\n}\n",
	})
}

const tofuSums = "tofu_1.11.6_SHA256SUMS"

func tofuManifest() string {
	return "metadata-" + cache.Digest([]byte("https://github.com/opentofu/opentofu/releases/download/v1.11.6/"+tofuSums))
}

func pinBazelTofu(t testing.TB, ref string) string {
	// Bazel needs a pin to look up the manifest in --distdir. Only the
	// offline oracle gets this extra patch; Fazel runs the upstream lookup.
	offline := t.TempDir()
	if err := os.Symlink(filepath.Join(os.Getenv("BAZEL_DISTDIR"), tofuManifest()), filepath.Join(offline, tofuSums)); err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, ref, map[string]string{"tf.patch": tfPatch + `
diff --git a/tf/toolchains/tofu/toolchain.bzl b/tf/toolchains/tofu/toolchain.bzl
--- a/tf/toolchains/tofu/toolchain.bzl
+++ b/tf/toolchains/tofu/toolchain.bzl
@@ -25,4 +25,5 @@
     ctx.download(
         url = [ url_sha256sums],
+        sha256 = "452e3796ec4df49038130c4e987fa29f61d053737cdc39943b4ac55a6558fbd9",
         output = "sha256sums",
     )
`})
	return offline
}

// OpenTofu only invokes getent when it downloads a provider. rules_tf
// ignores the mirror command's exit code, so check its products directly.
func TestTofuMirror(t *testing.T) {
	if os.Getenv("FAZEL_TEST_NETWORK") != "1" {
		t.Skip("requires access to the OpenTofu provider registry")
	}
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	fixture := formatterFixture(t)
	checkout := func() string {
		dir := fixture()
		module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
		if err != nil {
			t.Fatal(err)
		}
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": strings.Replace(string(module), `mirror = {}`, `mirror = {"null": "hashicorp/null:3.2.4"}`, 1),
		})
		return dir
	}
	mirror := func(repos string) map[string]fingerprint {
		t.Helper()
		dirs, err := filepath.Glob(filepath.Join(repos, "*", "mirror", "registry.opentofu.org", "hashicorp", "null"))
		if err != nil || len(dirs) != 1 {
			t.Fatalf("expected one null provider mirror in %s, got %v: %v", repos, dirs, err)
		}
		files := project{}.scan(t, dirs[0], dirs[0])
		for _, name := range []string{"index.json", "3.2.4.json", "terraform-provider-null_3.2.4_linux_amd64.zip"} {
			if _, ok := files[name]; !ok {
				t.Fatalf("missing %s in %v", name, files)
			}
		}
		return files
	}
	ref, root := checkout(), t.TempDir()
	offline := pinBazelTofu(t, ref)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "run", "--distdir="+offline, "//:format")...)
	want := mirror(filepath.Join(root, "*", "external"))
	local := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	for _, worker := range []string{local, t.TempDir()} {
		dir := checkout()
		args := []string{"run", "--stats", "--cache-dir=" + worker, "--remote-cache=" + remote.URL}
		if worker == local {
			args = append(args, "--remote-upload")
		} else {
			args = append(args, "--repository_disable_download")
		}
		log := run(t, dir, s.binary, append(args, "//:format")...)
		var st stats
		if err := json.Unmarshal(log, &st); err != nil || st.Hit != (worker != local) || st.Hit && (st.Evaluations != 0 || st.Restored != 3) {
			t.Fatalf("unexpected build: %s: %v", log, err)
		}
		got := mirror(filepath.Join(worker, "repositories"))
		compareProducts(t, want, got)
		compareProducts(t, got, want)
		t.Logf("%d provider files match Bazel: %s", len(want), log)
	}
}

func TestGofumpt(t *testing.T) {
	s := setup(t)
	checkout := formatterFixture(t)
	ref, root := checkout(), t.TempDir()
	offline := pinBazelTofu(t, ref)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "run", "--distdir="+offline, "//:format")...)
	want, err := os.ReadFile(filepath.Join(ref, "fix.go"))
	if err != nil || string(want) != "package demo\n\nfunc f() int { return 42 }\n" {
		t.Fatalf("Bazel gofumpt: %q: %v", want, err)
	}
	python, err := os.ReadFile(filepath.Join(ref, "fix.py"))
	if err != nil || string(python) != "values = [1, 2, 3]\n" {
		t.Fatalf("Bazel Ruff: %q: %v", python, err)
	}
	tf, err := os.ReadFile(filepath.Join(ref, "fix.tf"))
	if err != nil || string(tf) != "locals {\n  values = [1, 2, 3]\n}\n" {
		t.Fatalf("Bazel OpenTofu: %q: %v", tf, err)
	}
	// Registration alone doesn't read def.bzl, so check that both edits
	// actually landed and that the whole file matches Bazel's patcher.
	oracle, err := filepath.Glob(filepath.Join(root, "*", "external", "rules_tf+", "tf", "def.bzl"))
	if err != nil || len(oracle) != 1 {
		t.Fatalf("expected one Bazel rules_tf repository, got %v: %v", oracle, err)
	}
	patched, err := os.ReadFile(oracle[0])
	if err != nil || !bytes.Contains(patched, []byte("validation_tags = None")) || !bytes.Contains(patched, []byte("else validation_tags")) {
		t.Fatalf("missing patched Bazel tf/def.bzl: %v", err)
	}
	dist, original := t.TempDir(), os.Getenv("BAZEL_DISTDIR")
	files, err := os.ReadDir(original)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if filepath.Ext(file.Name()) != ".tgz" {
			if err := os.Symlink(filepath.Join(original, file.Name()), filepath.Join(dist, file.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("BAZEL_DISTDIR", dist)
	local := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		for _, worker := range []string{local, t.TempDir()} {
			warm := worker != local
			dir := checkout()
			log := run(t, dir, s.binary, "run", "--repository_disable_download", "--stats", "--cache-dir="+worker, "--remote-cache="+remote.URL, "//:format")
			var st stats
			if err := json.Unmarshal(log, &st); err != nil || st.Hit != warm || warm && (st.Executed != 0 || st.Evaluations != 0) {
				t.Fatalf("warm=%v: %s: %v", warm, log, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "fix.go")); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("Fazel gofumpt: %q: %v", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "fix.py")); err != nil || !bytes.Equal(got, python) {
				t.Fatalf("Fazel Ruff: %q: %v", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "fix.tf")); err != nil || !bytes.Equal(got, tf) {
				t.Fatalf("Fazel OpenTofu: %q: %v", got, err)
			}
			t.Logf("version=%q warm=%v: %s", version, warm, log)
		}
	}
	matches, err := filepath.Glob(filepath.Join(local, "repositories", "*", "tf", "def.bzl"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one shared rules_tf repository, got %v: %v", matches, err)
	}
	if got, err := os.ReadFile(matches[0]); err != nil || !bytes.Equal(got, patched) {
		t.Fatalf("patched tf/def.bzl differs from Bazel: %v", err)
	}
	// Replacing the local manifest must invalidate even a warm graph. A
	// duplicate entry cannot authorize a second digest for the same ZIP.
	sumsPath := filepath.Join(dist, tofuManifest())
	data, err := os.ReadFile(sumsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sumsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sumsPath, append(data, data...), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), s.binary, "run", "--repository_disable_download", "--cache-dir="+local, "//:format")
	cmd.Dir = checkout()
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("invalid OpenTofu")) {
		t.Fatalf("duplicate OpenTofu checksums: %v: %s", err, log)
	}
}

// Stress one upstream :all registration with many distinct types, keeping
// the payload constant so reanalysis doesn't benchmark 256 downloads.
func BenchmarkMultitoolRegistrations(b *testing.B) {
	benchmarkMultitool(b, false)
}

func BenchmarkMultitoolRecursive(b *testing.B) {
	benchmarkMultitool(b, true)
}

func benchmarkMultitool(b *testing.B, recursive bool) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	lintWorkspace(b)
	if recursive {
		editArchiveSource(b, filepath.Join(os.Getenv(lintProject.src), "MODULE.bazel"),
			"@project_tools//toolchains:all", "@project_tools//...")
	}
	const count = 256
	const tool = `{"binaries":[{"kind":"file","os":"linux","cpu":"x86_64",
 "url":"https://github.com/kormide/diffutils-prebuilt/releases/download/3.12/cmp_linux_amd64",
 "sha256":"a9758cc4647738ffde132df194bc29e2a99cf8b62b80c01ae267a9eb17dc330b"}]}`
	lock := make(map[string]json.RawMessage)
	for i := range count {
		lock[fmt.Sprintf("cmp%d", i)] = json.RawMessage(tool)
	}
	data, err := json.Marshal(lock)
	if err != nil {
		b.Fatal(err)
	}
	build := fmt.Sprintf(`exports_files(["multitool.lock.json", "bash.patch"])
filegroup(name="tools", srcs=["@project_tools//tools/cmp%%d" %% i for i in range(%d)])
`, count)
	checkout := func() string {
		dir := lintProject.checkout(b)
		writeWorkspace(b, dir, map[string]string{"BUILD": build, "multitool.lock.json": string(data)})
		return dir
	}
	ref := checkout()
	const target = "//:tools"
	run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", "--jobs=8", target)...)
	bin, err := filepath.EvalSymlinks(filepath.Join(ref, "bazel-bin"))
	if err != nil {
		b.Fatal(err)
	}
	want := lintProject.scanWithRepositories(b, bin, ref, filepath.Join(bin, "../../../../../external"))
	if len(want) != count {
		b.Fatalf("Bazel produced %d tools, want %d", len(want), count)
	}
	args := []string{"--jobs=8", "--repository_disable_download", target}
	type client struct{ dir, disk, name string }
	clients := map[string]client{}
	for _, binary := range []string{s.binary, os.Getenv("FAZEL_BENCHMARK_BASELINE")} {
		if binary == "" {
			continue
		}
		c := client{checkout(), b.TempDir(), "fazel"}
		if binary != s.binary {
			c.name = "baseline"
		}
		clients[binary] = c
		suite{binary: binary}.build(b, c.dir, c.disk, args...)
	}
	samples := buildSamples{}
	benchmarkAnalysis(b, s, func(tool suite, i int) int64 {
		c := clients[tool.binary]
		writeWorkspace(b, c.dir, map[string]string{"BUILD": build + fmt.Sprintf("# edit %d\n", i)})
		start := time.Now()
		st := tool.build(b, c.dir, c.disk, args...)
		wall := time.Since(start)
		if st.Hit || st.Restored != count || st.Executed != 0 {
			b.Fatalf("expected reanalysis and %d tool links: %+v", count, st)
		}
		got := lintProject.scanWithRepositories(b, filepath.Join(c.dir, "fazel-bin"), c.dir, filepath.Join(c.disk, "repositories"))
		if len(got) != count {
			b.Fatalf("got %d tools, want %d", len(got), count)
		}
		compareProducts(b, want, got)
		samples.record(b, c.name, wall, st, len(want))
		return st.Analysis
	})
	samples.report(b)
}

// The hub generates a toolchain per platform and wraps the selected
// executable to run in BUILD_WORKSPACE_DIRECTORY.
func TestMultitool(t *testing.T) {
	s := setup(t)
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(bytes.Replace(module, []byte(`module(name = "demo")`), []byte(`module(name = "demo")
bazel_dep(name = "rules_multitool", version = "1.11.1")
bazel_dep(name = "buildifier_prebuilt", version = "10.3.0.1")
mt = use_extension("@rules_multitool//multitool:extension.bzl", "multitool", dev_dependency = True)
mt.hub(lockfile = "//:multitool.lock.json")
use_repo(mt, "multitool")
single_version_override(module_name = "rules_multitool", patches = ["//:shell.patch"], patch_strip = 1)`), 1)),
			"shell.patch": `--- a/multitool/private/run_in.template.sh
+++ b/multitool/private/run_in.template.sh
@@ -1 +1 @@
-#!/usr/bin/env bash
+#!` + os.Getenv("BAZEL_SH") + "\n",
			"BUILD": `exports_files(["bash.patch", "shell.patch", "multitool.lock.json"])
alias(name = "format", actual = "@multitool//tools/buildifier:workspace_root")`,
			"multitool.lock.json": `{"buildifier":{"binaries":[
  {"kind":"file","os":"macos","cpu":"arm64","url":"https://example.invalid/unused","sha256":"acd6c073fe7fba522e01493d624bef9ce10fb9792fc49edf8447a8e17983b2ac"},
  {"kind":"file","os":"linux","cpu":"x86_64","url":"https://github.com/bazelbuild/buildtools/releases/download/v10.3.0/buildifier-linux-amd64","sha256":"5593d3228f4b1d81a43d6f9672dccd9c09bb760352e5c990250475f03f541e0a"}
]}}`,
			"fix.bzl": "X=[1,2,3]\n",
		})
		return dir
	}
	ref := checkout()
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "run", "//:format", "--", "fix.bzl")...)
	want, err := os.ReadFile(filepath.Join(ref, "fix.bzl"))
	if err != nil || string(want) != "X = [1, 2, 3]\n" {
		t.Fatalf("Bazel multitool: %q: %v", want, err)
	}
	p := project{name: "multitool", count: 1}
	products := p.products(t, filepath.Join(ref, "bazel-bin"))
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		local := t.TempDir()
		remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
		defer remote.Close()
		for _, warm := range []bool{false, true} {
			dir := checkout()
			args := []string{"run", "--stats", "--cache-dir=" + local}
			if warm {
				args[2] = "--cache-dir=" + t.TempDir()
				args = append(args, "--remote-cache="+remote.URL)
			}
			log := run(t, dir, s.binary, append(args, "//:format", "--", "fix.bzl")...)
			var st stats
			if err := json.Unmarshal(log, &st); err != nil || st.Hit != warm || st.Executed+st.Restored != 2 || (st.Restored == 2) != warm {
				t.Fatalf("warm=%v: %s: %v", warm, log, err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "fix.bzl")); err != nil || !bytes.Equal(data, want) {
				t.Fatalf("Fazel multitool: %q: %v", data, err)
			}
			if version != "" {
				compareProducts(t, products, p.products(t, filepath.Join(dir, "fazel-bin")))
			}
		}
	}
}

// bazel_lib and its compatibility module publish distinct tools with the
// same basename. The read-only Nix distdir can supply only one of them.
func TestCopyDirectoryReleases(t *testing.T) {
	s := setup(t)
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + `
old = use_extension("@aspect_bazel_lib//lib:extensions.bzl", "toolchains")
use_repo(old, old_tool = "copy_directory_linux_amd64")
use_repo(tools, new_tool = "copy_directory_linux_amd64")`,
			"BUILD": `exports_files(["bash.patch"])
genrule(name = "both", srcs = ["@old_tool//:copy_directory", "@new_tool//:copy_directory"],
    outs = ["pins"], cmd = "sha256sum $(SRCS) | cut -c1-64 > $@")`,
		})
		return dir
	}
	const old = "41ac42192b61bc4a4ee810117ab53639065ea7fb751579e2704a095171f18e9e"
	const current = "aa715b8574d821cea6a83f866e33239a7a7d283db9d3bb141b7f9966d4a8dc67"
	local := t.TempDir()
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "--repository_disable_download", "//:both")
	cmd.Dir = checkout()
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(old)) || !bytes.Contains(log, []byte(current)) || !bytes.Contains(log, []byte("downloads disabled")) {
		t.Fatalf("expected offline release collision: %v %s", err, log)
	}
	if os.Getenv("FAZEL_TEST_NETWORK") != "1" {
		return
	}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		for _, warm := range []bool{false, true} {
			args := []string{"//:both"}
			if warm || version != "" {
				if err := os.RemoveAll(filepath.Join(local, "repositories")); err != nil {
					t.Fatal(err)
				}
				args = append([]string{"--repository_disable_download"}, args...)
			}
			dir := checkout()
			st := s.build(t, dir, local, args...)
			got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/pins"))
			if err != nil || string(got) != old+"\n"+current+"\n" || st.Hit != warm || warm && (st.Evaluations != 0 || st.Restored != 1) {
				t.Fatalf("version=%q warm=%t: %q %+v: %v", version, warm, got, st, err)
			}
		}
	}
}

// Load the actual Aspect extension before launching a workspace formatter.
// Disable uploads independently of DO_NOT_TRACK, which the test toggles.
func TestAspectTelemetry(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	t.Setenv("ASPECT_TOOLS_TELEMETRY_ENDPOINT", "")
	t.Setenv("ASPECT_TOOLS_TELEMETRY", "has_bazel_tool")
	t.Setenv("DO_NOT_TRACK", "1")
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"MODULE.bazel": string(module) + `
bazel_dep(name = "aspect_tools_telemetry", version = "0.5.2")
bazel_dep(name = "bazel_env.bzl", version = "0.11.1")
tel = use_extension("@aspect_tools_telemetry//:extension.bzl", "telemetry")
use_repo(tel, "aspect_tools_telemetry_report")`,
		"BUILD": `load("@aspect_tools_telemetry_report//:defs.bzl", "TELEMETRY")
load("@bazel_env.bzl//:bazel_env.bzl", "bazel_env")
exports_files(["bash.patch"])
bazel_env(name = "env", tools = {"format": ":format"}, toolchains = {"node": "@rules_nodejs//nodejs:toolchain_type"})
genrule(name = "format", srcs = ["@aspect_tools_telemetry_report//:report.json"], outs = ["format.sh"],
    executable = True, cmd = """echo '#!` + os.Getenv("BAZEL_SH") + `' > $@
echo 'sed -i "s/ *$$//" "$$BUILD_WORKSPACE_DIRECTORY/input"' >> $@
sed 's/^/# /' $< >> $@""")`,
		"input": "hello   \n",
	}
	ref, dir, local := vitestSDKProject.checkout(t), vitestSDKProject.checkout(t), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "run", "--repo_env=DO_NOT_TRACK=1", "--repo_env=ASPECT_TOOLS_TELEMETRY_ENDPOINT=", "//:format")...)
	run(t, dir, s.binary, "run", "--cache-dir="+local, "//:format")
	for _, root := range []string{dir, ref} {
		if data, err := os.ReadFile(filepath.Join(root, "input")); err != nil || string(data) != "hello\n" {
			t.Fatalf("formatter: %q, %v", data, err)
		}
	}
	p := project{name: "Aspect telemetry", count: 1}
	compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	t.Setenv("DO_NOT_TRACK", "")
	for _, exists := range []bool{false, true} {
		if exists {
			writeWorkspace(t, dir, map[string]string{"tools/bazel": ""})
		}
		run(t, dir, s.binary, "run", "--cache-dir="+local, "//:format")
		content, err := os.ReadFile(filepath.Join(dir, "fazel-bin/format.sh"))
		if err != nil || !bytes.Contains(content, []byte(fmt.Sprintf(`"has_bazel_tool": %t`, exists))) {
			t.Fatalf("expected tool existence %t: %s %v", exists, content, err)
		}
	}
}

func TestRepositoryToolSearch(t *testing.T) {
	s := setup(t)
	dir, local, first, second := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("FAZEL_TOOL_PATH", first+":"+second+":"+os.Getenv("FAZEL_TOOL_PATH"))
	t.Setenv("BAZEL_DISTDIR", t.TempDir())
	writeWorkspace(t, os.Getenv("BAZEL_DISTDIR"), map[string]string{"default.txt": "missing"})
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
seed = use_repo_rule("//:find.bzl", "seed")
seed(name="upstream", text="")
find = use_repo_rule("//:find.bzl", "find")
find(name="found")`,
		"find.bzl": fmt.Sprintf(`def _seed(ctx):
    ctx.file("BUILD", 'exports_files(["input"])')
    ctx.file("input", ctx.attr.text)
seed = repository_rule(implementation=_seed, attrs={"text":attr.string()})

def _impl(ctx):
    ctx.download("https://example.invalid/default.txt", "fallback", sha256="%x")
    tool = ctx.which("fazel-probe")
    suffix = ctx.path(Label("//:suffix"))
    # Only the string watch can see a change to this sibling: the command
    # receives a string, not a label or the original ctx.path object.
    extra = str(suffix.dirname) + "/extra text"
    ctx.watch(extra)
    result = ctx.execute([tool]).stdout if tool else ctx.read("fallback")
    result += ctx.execute(["cat", extra]).stdout
    result += ctx.execute(["cat", ctx.path(Label("@upstream//:input"))]).stdout
    if suffix.dirname.get_child("config").is_dir:
        result += "-dir"
    ctx.file("BUILD", 'exports_files(["result"])')
    ctx.file("result", result + (ctx.read(suffix) if suffix.exists else ""))
    return ctx.repo_metadata(reproducible=True)
find = repository_rule(implementation=_impl)`, sha256.Sum256([]byte("missing"))),
		"BUILD": `genrule(name="check", srcs=["@found//:result"], outs=["answer"], cmd="cat $< > $@")`,
	})
	check := func(want string, warm bool) {
		t.Helper()
		st := s.build(t, dir, local, "//:check")
		got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/answer"))
		if err != nil || string(got) != want || st.Hit != warm {
			t.Fatalf("want %q warm=%v, got %q %+v %v", want, warm, got, st, err)
		}
	}
	check("missing", false)
	for _, step := range []struct{ path, text string }{{second, "second"}, {first, "first"}, {first, "edited"}} {
		// A child process (e.g. OpenTofu) can look up a home directory
		// through getent when the repository command has no HOME.
		script := "#!" + os.Getenv("BAZEL_SH") + "\ngetent passwd 0 >/dev/null && printf " + step.text
		if err := os.WriteFile(filepath.Join(step.path, "fazel-probe"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		check(step.text, false)
	}
	check("edited", true)
	writeWorkspace(t, dir, map[string]string{"suffix": "!"})
	check("edited!", false)
	writeWorkspace(t, dir, map[string]string{"suffix": "?"})
	check("edited?", false)
	writeWorkspace(t, dir, map[string]string{"extra text": "-one"})
	check("edited-one?", false)
	check("edited-one?", true)
	writeWorkspace(t, dir, map[string]string{"extra text": "-two"})
	check("edited-two?", false)
	// The importing rule and all its direct arguments stay identical.
	// Only a generated repository read by the command has changed.
	editArchiveSource(t, filepath.Join(dir, "MODULE.bazel"), `text=""`, `text="-transitive"`)
	check("edited-two-transitive?", false)
	check("edited-two-transitive?", true)
	// Reuse the reproducible repository on a graph miss. Its cached
	// directory probe must still invalidate both caches on the next build.
	editArchiveSource(t, filepath.Join(dir, "BUILD"), "genrule(", "# reload\ngenrule(")
	check("edited-two-transitive?", false)
	if err := os.Mkdir(filepath.Join(dir, "config"), 0755); err != nil {
		t.Fatal(err)
	}
	check("edited-two-transitive-dir?", false)
}

func TestRepositoryCommandEnvironment(t *testing.T) {
	s := setup(t)
	t.Setenv("FAZEL_REPO_PROBE", "inherited")
	dir, local := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
probe = use_repo_rule("//:env.bzl", "probe")
probe(name="probe")`,
		"env.bzl": `def _probe(ctx):
    env = {"INPUT": str(ctx.path(Label("//:input"))), "FAZEL_REPO_PROBE": "override"}
    result = ctx.execute(["bash", "-ec", 'printf "%s:%s" "$(cat "$INPUT")" "$FAZEL_REPO_PROBE"; printf ":err" >&2'],
                         environment=env, quiet=False)
    inherited = ctx.execute(["bash", "-ec", 'printf ":%s" "$FAZEL_REPO_PROBE"'], quiet=True)
    ctx.file("BUILD", 'exports_files(["output"])')
    ctx.file("output", result.stdout + result.stderr + inherited.stdout)
probe = repository_rule(implementation=_probe, environ=["FAZEL_REPO_PROBE"])`,
		"input": "one",
		"BUILD": `genrule(name="copy", srcs=["@probe//:output"], outs=["out"], cmd="cat $< > $@")`,
	})
	check := func(msg, want string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
		cmd.Dir = dir
		log, err := cmd.CombinedOutput()
		if err != nil || !bytes.Contains(log, []byte(msg)) || !bytes.Contains(log, []byte(":err")) || bytes.Contains(log, []byte(":inherited")) {
			t.Fatalf("command log: %q, %v", log, err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/out")); err != nil || string(data) != want {
			t.Fatalf("want %q: %q, %v", want, data, err)
		}
	}
	t.Setenv("USE_BAZEL_VERSION", "")
	check("one:override", "one:override:err:inherited")
	writeWorkspace(t, dir, map[string]string{"input": "two"})
	check("two:override", "two:override:err:inherited")
	editArchiveSource(t, filepath.Join(dir, "env.bzl"), `"override"`, "None")
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("invalid environment value")) {
		t.Fatalf("Bazel 7 accepted None: %s (%v)", log, err)
	}
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	check("two:", "two::err:inherited")
}

func TestGeneratedRepositoryPayload(t *testing.T) {
	s := setup(t)
	dir, local, dist := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("BAZEL_DISTDIR", dist)
	writeWorkspace(t, dist, map[string]string{"seed.txt": "seed"})
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
generate = use_repo_rule("//:generate.bzl", "generate")
generate(name="assets")`,
		"generate.bzl": fmt.Sprintf(`def _impl(ctx):
    pin = "%x"
    ctx.download("https://example.invalid/seed.txt", "inputs/seed", sha256=pin)
    ctx.download("https://example.invalid/seed.txt", "prefix", sha256=pin)
    ctx.file("prefix", "start:", executable=True)
    ctx.file("payload", ctx.read("inputs/seed") * 300000, executable=False)
    ctx.file("empty", "")
    ctx.file("BUILD", 'exports_files(["payload", "prefix", "empty"])')
    return ctx.repo_metadata(reproducible=True, attrs_for_reproducibility={})
generate = repository_rule(implementation=_impl)`, sha256.Sum256([]byte("seed"))),
		"BUILD": `genrule(name="copy", srcs=["@assets//:prefix", "@assets//:empty", "@assets//:payload", "suffix"],
    outs=["copy.txt"], cmd="test -x $(location @assets//:prefix) && cat $(SRCS) > $@")`,
		"suffix": "",
	})
	// A bad download must fail even when the rule replaces the file
	// before anything reads it or requests its filesystem path.
	rule := filepath.Join(dir, "generate.bzl")
	editArchiveSource(t, rule, `"prefix", sha256=pin`, `"prefix", sha256="0" * 64`)
	bad := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
	bad.Dir = dir
	if out, err := bad.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("download checksum mismatch for seed.txt")) {
		t.Fatalf("overwritten download: %v %s", err, out)
	}
	editArchiveSource(t, rule, `"prefix", sha256="0" * 64`, `"prefix", sha256=pin`)
	remote := smallEntryCache(t)
	s.build(t, dir, local, remote, "--remote-upload", "//:copy")
	// Damage the published tree without changing size, mtime or mode.
	files, err := filepath.Glob(filepath.Join(local, "repositories/*/payload"))
	if err != nil || len(files) != 1 {
		t.Fatalf("missing generated payload: %v %v", files, err)
	}
	info, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteFile(files[0], bytes.Repeat([]byte("bad!"), 300000), info.Mode()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(files[0], info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// Small generated inputs must also keep their original identity on
	// graph hits, even if the local copy has been overwritten.
	if err := cache.WriteFile(filepath.Join(filepath.Dir(files[0]), "prefix"), []byte("wrong:"), 0555); err != nil {
		t.Fatal(err)
	}
	if st := s.build(t, dir, local, "//:copy"); !st.Hit || st.Restored != 1 {
		t.Fatalf("damaged repository changed cached inputs: %+v", st)
	}
	editArchiveSource(t, filepath.Join(dir, "BUILD"), "genrule(", "# reload\ngenrule(")
	if st := s.build(t, dir, local, remote, "--remote-upload", "//:copy"); st.Hit || st.Restored != 1 {
		t.Fatalf("damaged repository changed action inputs: %+v", st)
	}
	// Only the graph fits the remote cache. Rebuild the missing action
	// from the captured repository, then change its other input offline.
	editArchiveSource(t, filepath.Join(dir, "BUILD"), "genrule(", "# reload again\ngenrule(")
	s.build(t, dir, local, remote, "--remote-upload", "//:copy")
	fresh := t.TempDir()
	if st := s.build(t, dir, fresh, remote, "//:copy"); !st.Hit || st.Evaluations != 0 || st.Executed != 1 {
		t.Fatalf("fresh worker: %+v", st)
	}
	writeWorkspace(t, dir, map[string]string{"suffix": "!"})
	if st := s.build(t, dir, fresh, "//:copy"); !st.Hit || st.Executed != 1 {
		t.Fatalf("expected a new action: %+v", st)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/copy.txt")); err != nil || string(data) != "start:"+strings.Repeat("seed", 300000)+"!" {
		t.Fatalf("wrong generated payload: %d bytes, %v", len(data), err)
	}

	// A rule can suggest pins for its next invocation, but it cannot
	// simultaneously declare this invocation reproducible.
	editArchiveSource(t, rule, `reproducible=True, attrs_for_reproducibility={}`, `attrs_for_reproducibility={"sha256": {"linux": "pin"}}`)
	s.build(t, dir, local, "//:copy")
	editArchiveSource(t, rule, `attrs_for_reproducibility=`, `reproducible=True, attrs_for_reproducibility=`)
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("attrs_for_reproducibility can only be specified if reproducible is False")) {
		t.Fatalf("conflicting reproducibility claim: %v %s", err, out)
	}
}

// Gazelle probes BUILD after fetching a module. A directory of the same
// name must not suppress generation, even on a case-insensitive filesystem.
func TestRepositoryPathKind(t *testing.T) {
	s := setup(t)
	dir, local := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="platforms", version="1.1.0")
probe = use_repo_rule("//:probe.bzl", "probe")
probe(name="probe")`,
		"BUILD": `genrule(name="copy", srcs=["@probe//:report"], outs=["out"], cmd="cat $< > $@")`,
		"probe.bzl": `def _probe(ctx):
    ctx.file("src/BUILD/child", "")
    ctx.file("src/BUILD.bazel", "")
    root = ctx.path(Label("//:BUILD")).dirname
    paths = [ctx.path(n) for n in [".", "src/BUILD", "src/BUILD.bazel", "missing"]]
    paths.extend([root, root.get_child("candidate")])
    ctx.file("report", str([(p.exists, p.is_dir) for p in paths]) + str(ctx.path(Label("//:pointer")).is_dir))
    ctx.file("BUILD", 'exports_files(["report"])')
probe = repository_rule(implementation=_probe)`,
		"candidate": "",
	})
	if err := os.Symlink("candidate", filepath.Join(dir, "pointer")); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		if version == "" {
			s.bazel(t, dir, "--enable_bzlmod", "--registry=file://"+os.Getenv("BAZEL_REGISTRY"), "//:copy")
		} else {
			run(t, dir, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:copy")...)
		}
		want, err := os.ReadFile(filepath.Join(dir, "bazel-bin/out"))
		if err != nil {
			t.Fatal(err)
		}
		for _, warm := range []bool{false, true} {
			st := s.build(t, dir, local, "//:copy")
			got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/out"))
			if err != nil || !bytes.Equal(got, want) || st.Hit != warm {
				t.Fatalf("version=%q want %s warm=%t, got %s %+v %v", version, want, warm, got, st, err)
			}
		}
	}
	// Existence is unchanged, but both the path and its symlink now denote a directory.
	name := filepath.Join(dir, "candidate")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(name, 0755); err != nil {
		t.Fatal(err)
	}
	st := s.build(t, dir, local, "//:copy")
	if got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/out")); err != nil || st.Hit || !strings.HasSuffix(string(got), "(True, True)]True") {
		t.Fatalf("file replaced by directory: %s %+v %v", got, st, err)
	}
}

func TestArchiveInspection(t *testing.T) {
	s := setup(t)
	dir, dist, local := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("BAZEL_DISTDIR", dist)
	sum := writeArchive(t, dist, "sdk.tar", map[string]string{"VERSION": "original"})
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": fmt.Sprintf(`module(name="demo")
sdk = use_repo_rule("//:sdk.bzl", "sdk")
sdk(name="sdk", digest="%x")`, sum),
		"sdk.bzl": `def _sdk(ctx):
    ctx.download_and_extract("https://example.invalid/sdk.tar", sha256=ctx.attr.digest, output="lib")
    version = ctx.path("lib/VERSION")
    if not version.exists or version.is_dir or not version.dirname.is_dir or ctx.delete("scratch"):
        fail("unexpected archive contents")
    value = ctx.read(version)
    if not ctx.delete(version):
        fail("expected to delete VERSION")
    ctx.file("lib/VERSION", "new")
    ctx.file("report", value)
    ctx.file("BUILD", 'exports_files(["report", "lib/VERSION"])')
sdk = repository_rule(implementation=_sdk, attrs={"digest":attr.string()})`,
		"BUILD": `genrule(name="copy", srcs=["@sdk//:report","@sdk//:lib/VERSION"], outs=["result"], cmd="cat $(SRCS) > $@")`,
	})
	build := func() string {
		t.Helper()
		st := s.build(t, dir, local, "--repository_disable_download", "//:copy")
		data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/result"))
		if err != nil || st.Hit {
			t.Fatalf("expected reanalysis: %+v, %v", st, err)
		}
		return string(data)
	}
	if got := build(); got != "originalnew" {
		t.Fatal(got)
	}
	// Re-read the original VERSION without the archive or a second SDK tree.
	t.Setenv("BAZEL_DISTDIR", t.TempDir())
	editArchiveSource(t, filepath.Join(dir, "BUILD"), "genrule(", "# reload\ngenrule(")
	if got := build(); got != "originalnew" {
		t.Fatal(got)
	}
	// A path converted to a string must keep pointing to the original
	// snapshot, even if the overlaid tree is already in the cache.
	t.Setenv("BAZEL_DISTDIR", dist)
	editArchiveSource(t, filepath.Join(dir, "sdk.bzl"), "value = ctx.read(version)", "value = str(version)")
	result := build()
	data, err := os.ReadFile(strings.TrimSuffix(result, "new"))
	if err != nil || string(data) != "original" {
		t.Fatalf("exposed version path: %q: %s, %v", result, data, err)
	}
	// Replay a reproducible directory walk on a BUILD edit, then change
	// observations from the original walk without changing its arguments.
	writeWorkspace(t, dir, map[string]string{
		"sdk.bzl": `def _sdk(ctx):
    ctx.download_and_extract("https://example.invalid/sdk.tar", sha256=ctx.attr.digest, output="lib")
    names = [child.basename for child in ctx.path("lib").readdir()]
    ctx.file("report", ",".join(names) + ctx.getenv("SDK_MODE") + ctx.read(Label("//:suffix")))
    ctx.file("BUILD", 'exports_files(["report", "lib/VERSION"])')
    return ctx.repo_metadata(reproducible=True)
sdk = repository_rule(implementation=_sdk, attrs={"digest":attr.string()})`,
		"suffix": "!",
	})
	t.Setenv("SDK_MODE", "a")
	if got := build(); got != "VERSIONa!original" {
		t.Fatal(got)
	}
	editArchiveSource(t, filepath.Join(dir, "BUILD"), "# reload", "# reload again")
	if got := build(); got != "VERSIONa!original" {
		t.Fatal(got)
	}
	writeWorkspace(t, dir, map[string]string{"suffix": "?"})
	if got := build(); got != "VERSIONa?original" {
		t.Fatal(got)
	}
	t.Setenv("SDK_MODE", "b")
	if got := build(); got != "VERSIONb?original" {
		t.Fatal(got)
	}
}

func TestDirectRepoRules(t *testing.T) {
	s := setup(t)
	dist := t.TempDir()
	sum := writeArchive(t, dist, "sample.tar", map[string]string{"data": "from archive\n"}, [2]string{"alias", "data"})
	p := project{"Direct repository rules", "MODULE_DIRECT", []string{"//:read"}, 1}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": fmt.Sprintf(`module(name="demo")
archive = use_repo_rule("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")
archive(name="assets", url="https://example.invalid/sample.tar", sha256="%x",
        build_file="//patches:assets.BUILD", patches=["//patches:first.diff", "//patches:second.diff"],
        patch_args=["-p0", "-p1"], patch_cmds=["echo post >> data"])
generate = use_repo_rule("//:local.bzl", "generate")
generate(name="first", digest="%x")
generate(name="second")
unpack = use_repo_rule("//:local.bzl", "unpack")
unpack(name="nested", digest="%x")`, sum, sum, sum),
			"local.bzl": `def _generate(ctx):
    ctx.file("BUILD", 'exports_files(["name"])')
    ctx.file("data/name", ctx.name + "\n")
    if ctx.attr.digest:
        ctx.download_and_extract("https://example.invalid/sample.tar", output="data/sdk", sha256=ctx.attr.digest)
        ctx.file("data/name", ctx.read("data/name") + ctx.read("data/sdk/data"))
    ctx.symlink(ctx.path(".").get_child("data/name"), "name")
    if ctx.read("name") != ctx.name + "\n" + ("from archive\n" if ctx.attr.digest else ""):
        fail("missing name")
generate = repository_rule(implementation=_generate, attrs={"digest": attr.string()})

def _unpack(ctx):
    result = ctx.download_and_extract(
        url=["https://example.invalid/sample.tar"], output="sdk/lib", sha256=ctx.attr.digest, canonical_id="sample")
    src = ctx.path("sdk/lib/alias")
    if not src.exists or ctx.read(src.dirname.get_child("data")) != "from archive\n":
        fail("missing primary archive")
    ctx.download_and_extract(url="https://example.invalid/sample.tar", output="sdk/extra", sha256=ctx.attr.digest)
    ctx.file("sdk/extra/scratch", "temporary")
    if not ctx.delete(ctx.path("sdk/extra")) or ctx.delete("sdk/extra"):
        fail("incorrect delete result")
    ctx.file("sdk/extra/data", "replaced\n", executable=False)
    if ctx.path("sdk/extra/scratch").exists or ctx.path("sdk/extra/alias").exists:
        fail("stale files after delete")
    ctx.symlink(src, "bin/nested/data")
    ctx.file("BUILD", 'exports_files(["bin/nested/data", "sdk/extra/data", "receipt", "sdk/lib/generated", "mirror/tool"])')
    ctx.template("receipt", ctx.path(Label("//:receipt.in")), {
        "{pin}": "{sha256}",
        "{sha256}": result.sha256,
        "{text}": ctx.read(src),
    }, executable=False)
    cmd = ctx.execute(["bash", "-ec", """
test "$1" = "$SOURCE"
cat receipt > "$(dirname "$SOURCE")/generated"
mkdir mirror
head -c 1048576 /dev/zero > mirror/tool
cat receipt >> mirror/tool
chmod +x mirror/tool
""", "_", str(src)], environment={"SOURCE": str(src)})
    if cmd.return_code:
        fail(cmd.stderr)
unpack = repository_rule(implementation=_unpack, attrs={"digest": attr.string()})`,
			"patches/BUILD":        `exports_files(["assets.BUILD", "first.diff", "second.diff"])`,
			"patches/assets.BUILD": `filegroup(name="assets", srcs=["data"], visibility=["//visibility:public"])`,
			"patches/first.diff":   "--- a/data\n+++ b/data\n@@ -1 +1 @@\n-from archive\n+first\n",
			"patches/second.diff":  "--- a/data\n+++ b/data\n@@ -1 +1 @@\n-first\n+second\n",
			"receipt.in":           "{pin}\n{text}",
			"BUILD": `genrule(name="read", srcs=["@assets","@first//:name","@second//:name",
    "@nested//:bin/nested/data","@nested//:sdk/extra/data","@nested//:receipt","@nested//:sdk/lib/generated"],
    tools=["@nested//:mirror/tool"], outs=["result"], cmd="""
test ! -x $(location @nested//:receipt)
test -x $(location @nested//:mirror/tool)
sha256sum < $(location @nested//:mirror/tool) > $@
cat $(SRCS) >> $@
""")`,
		})
		return dir
	}
	ref := s.bazel(t, checkout(), append([]string{"--distdir=" + dist}, p.bazelTargets()...)...)
	want := p.products(t, ref)
	t.Setenv("BAZEL_DISTDIR", dist)
	local := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	for _, warm := range []bool{false, true} {
		dir := checkout()
		if warm {
			local = t.TempDir()
		}
		st := s.build(t, dir, local, "--remote-cache="+remote.URL, "//:read")
		if st.Hit != warm || st.Restored != p.expectedHits(warm) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
	dir := checkout()
	writeWorkspace(t, dir, map[string]string{"patches/second.diff": "--- a/data\n+++ b/data\n@@ -1 +1 @@\n-first\n+edited\n"})
	st := s.build(t, dir, local, p.targets...)
	got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/result"))
	if err != nil || st.Hit || st.Executed != 1 || !bytes.Contains(got, []byte("\nedited\npost\n")) {
		t.Fatalf("archive patch edit: %+v: %q: %v", st, got, err)
	}
	writeWorkspace(t, dir, map[string]string{"receipt.in": "edited {text}"})
	st = s.build(t, dir, local, p.targets...)
	got, err = os.ReadFile(filepath.Join(dir, "fazel-bin/result"))
	if err != nil || st.Hit || !bytes.HasSuffix(got, []byte("edited from archive\n")) {
		t.Fatalf("template edit: %+v: %q: %v", st, got, err)
	}
	for _, output := range []string{"data", "data/name/sdk"} {
		dir := checkout()
		editArchiveSource(t, filepath.Join(dir, "local.bzl"), `output="data/sdk"`, fmt.Sprintf("output=%q", output))
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:read")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(`overlaps repository file "data/name"`)) {
			t.Fatalf("overlapping archive %s: %v %s", output, err, log)
		}
	}
}

func registryWriter(t *testing.T, registry, dist string) func(string, string, string, map[string]string) {
	return func(name, version, deps string, files map[string]string) {
		t.Helper()
		dir := "modules/" + name + "/" + version + "/"
		mod := fmt.Sprintf("module(name=%q,version=%q)\n%s", name, version, deps)
		writeWorkspace(t, registry, map[string]string{dir + "MODULE.bazel": mod})
		if files == nil {
			return
		} // A losing version needs metadata only.
		files["MODULE.bazel"] = mod
		filename := name + "-" + version + ".tar"
		sum := writeArchive(t, dist, filename, files)
		src := fmt.Sprintf(`{"url":"https://example.invalid/%s","integrity":"sha256-%s"}`, filename, base64.StdEncoding.EncodeToString(sum[:]))
		writeWorkspace(t, registry, map[string]string{dir + "source.json": src})
	}
}

// The shell release declares 0.0.0 and requests Skylib 1.6.1. The root
// replaces both archives before discovery, including that transitive edge.
func TestArchiveOverride(t *testing.T) {
	s := setup(t)
	const module = `module(name="demo")
bazel_dep(name="rules_shell", version="91.0.0")
bazel_dep(name="bazel_skylib", repo_name="templates")
bazel_dep(name="rules_fuzzing", version="0.5.3")
archive_override(
    module_name="rules_shell",
    strip_prefix="rules_shell-0.10.0",
    integrity="sha256-Eu34wT1GxECKhg2k/RCbWOVvaM0et1d0YpH4np6mwXw=",
    urls=["https://github.com/bazel-contrib/rules_shell/releases/download/v0.10.0/rules_shell-v0.10.0.tar.gz"],
)
archive_override(
    module_name="bazel_skylib",
    patches=["//:fix.patch"],
    patch_strip=1,
    integrity="sha256-N837xvrv6pT3s3dgowXJjAiYERbCvJ6CHjtCMiH62Mg=",
    urls=["https://github.com/bazelbuild/bazel-skylib/releases/download/1.9.2/bazel-skylib-1.9.2.tar.gz"],
)
# Protobuf 36.2 uses this GitHub source archive rather than a release asset.
archive_override(
    module_name="rules_fuzzing",
    integrity="sha256-CCdEIsQ4NBbfX5gpQ+QNWBQfdJwJAIu3gEQO7OaxE+Q=",
    strip_prefix="rules_fuzzing-0.5.3",
    urls=[
        "https://mirror.example.invalid/rules_fuzzing/v0.5.3.tar.gz",
        "https://github.com/bazelbuild/rules_fuzzing/archive/v0.5.3.tar.gz",
    ],
)
`
	checkout := func(mod string) string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": mod,
			"BUILD": `load("@templates//rules:expand_template.bzl", "expand_template")
load("@templates//:version.bzl", "version")
load("@rules_shell//shell:sh_library.bzl", "sh_library")
load("@rules_fuzzing//fuzzing/private:util.bzl", "generate_file")
exports_files(["fix.patch"])
generate_file(name="script", output="script.in", contents="echo @VERSION@\n")
sh_library(name="scripts", srcs=["script.in"])
expand_template(name="render", template=":scripts", out="rendered.sh", substitutions={"@VERSION@":version})`,
			"fix.patch": `--- a/version.bzl
+++ b/version.bzl
@@ -17 +17 @@
-version = "1.9.2"
+version = "1.9.2-patched"
`,
		})
		return dir
	}
	p := project{"Archive overrides", "MODULE_ARCHIVE", []string{"//:render"}, 2}
	for _, version := range []string{"7.6.0", "9.3.3"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("USE_BAZEL_VERSION", version)
			mod := module
			if version == "9.3.3" {
				mod += `bazel_dep(name="platforms", version="1.1.0")`
			}
			ref := checkout(mod)
			if version == "9.3.3" {
				run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
			} else {
				s.bazel(t, ref, p.bazelTargets()...)
			}
			want := p.products(t, filepath.Join(ref, "bazel-bin"))
			remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
			defer remote.Close()
			build := func(dir string, flags ...string) stats {
				return s.build(t, dir, t.TempDir(), append(flags, "--remote-cache="+remote.URL, "--remote-upload", "//:render")...)
			}
			dist := os.Getenv("BAZEL_DISTDIR")
			flags := []string{"--repository_disable_download"}
			if os.Getenv("FAZEL_TEST_NETWORK") == "1" {
				// Omit just the source archive so this exercises the redirect
				// to codeload.github.com as well as the pinned release inputs.
				partial := t.TempDir()
				for _, f := range []string{"rules_shell-v0.10.0.tar.gz", "bazel-skylib-1.9.2.tar.gz"} {
					if err := os.Symlink(filepath.Join(dist, f), filepath.Join(partial, f)); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("BAZEL_DISTDIR", partial)
				flags = nil
			}
			dir := checkout(mod)
			if st := build(dir, flags...); st.Hit || st.Executed != 2 {
				t.Fatalf("cold archive build: %+v", st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
			t.Setenv("BAZEL_DISTDIR", t.TempDir())
			worker := checkout(mod)
			if st := build(worker, "--repository_disable_download"); !st.Hit || st.Evaluations != 0 || st.Restored != 2 {
				t.Fatalf("expected analysis-only archives to be omitted: %+v", st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(worker, "fazel-bin")))
			t.Setenv("BAZEL_DISTDIR", dist)
			editArchiveSource(t, filepath.Join(dir, "fix.patch"), "1.9.2-patched", "edited")
			st := build(dir, "--repository_disable_download")
			if got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/rendered.sh")); err != nil || string(got) != "echo edited\n" || st.Hit || st.Executed != 1 || st.Restored != 1 {
				t.Fatalf("patch edit: %q, %v, %+v", got, err, st)
			}
		})
	}
	for _, tc := range []struct{ mod, want string }{
		{strings.Replace(module, "sha256-CCdE", "sha256-ACdE", 1), "checksum mismatch"},
		{module + `local_path_override(module_name="rules_shell", path=".")`, "multiple overrides"},
		{strings.ReplaceAll(module, `name="rules_shell"`, `name="another"`), "unexpected module"},
	} {
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--repository_disable_download", "--cache-dir="+t.TempDir(), "//:render")
		cmd.Dir = checkout(tc.mod)
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(tc.want)) {
			t.Fatalf("wanted %q, got %v: %s", tc.want, err, log)
		}
	}
}

func TestModuleInclude(t *testing.T) {
	s := setup(t)
	for _, version := range []string{"7.6.0", "9.3.3"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("USE_BAZEL_VERSION", version)
			files := map[string]string{
				"MODULE.bazel": `module(name="demo")
path = "should-not-leak"
include("//deps:tools.MODULE.bazel")`,
				"deps/BUILD": "",
				"deps/tools.MODULE.bazel": `include("//deps:source.MODULE.bazel")
bazel_dep(name="templates")
bazel_dep(name="bazel_skylib", version="1.9.2")`,
				"deps/source.MODULE.bazel": `path = "first"
local_path_override(module_name="templates", path=path)`,
				"BUILD": `load("@bazel_skylib//rules:expand_template.bzl", "expand_template")
expand_template(name="render", template="@templates//:input", out="rendered", substitutions={"@USER@":"world"})`,
			}
			for _, dir := range []string{"first", "second"} {
				files[dir+"/MODULE.bazel"] = `module(name="templates")`
				files[dir+"/BUILD"] = `exports_files(["input"])`
				files[dir+"/input"] = dir + " @USER@\n"
			}
			if version == "9.3.3" {
				files["MODULE.bazel"] += "\nbazel_dep(name=\"platforms\", version=\"1.1.0\")"
				files["first/MODULE.bazel"] += `
include("//:sources.MODULE.bazel")
include("//:missing.MODULE.bazel", dev_dependency=True)`
				files["first/sources.MODULE.bazel"] = `bazel_dep(name="bazel_skylib", version="1.9.2")`
			}
			checkout := func() string {
				dir := t.TempDir()
				writeWorkspace(t, dir, files)
				return dir
			}
			p := project{"Module includes", "MODULE_INCLUDE", []string{"//:render"}, 1}
			ref := checkout()
			if version == "9.3.3" {
				run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
			} else {
				s.bazel(t, ref, p.bazelTargets()...)
			}
			want := p.products(t, filepath.Join(ref, "bazel-bin"))
			remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
			defer remote.Close()
			build := func(warm bool) string {
				t.Helper()
				dir := checkout()
				st := s.build(t, dir, t.TempDir(), "--repository_disable_download", "--remote-cache="+remote.URL, "--remote-upload", "//:render")
				if st.Hit != warm || (st.Restored == 1 && st.Evaluations == 0) != warm {
					t.Fatalf("warm=%v: %+v", warm, st)
				}
				return dir
			}
			compareProducts(t, want, p.products(t, filepath.Join(build(false), "fazel-bin")))
			const fragment = "deps/source.MODULE.bazel"
			original := files[fragment]
			files[fragment] = strings.Replace(original, "first", "second", 1)
			if got, err := os.ReadFile(filepath.Join(build(false), "fazel-bin/rendered")); err != nil || string(got) != "second world\n" {
				t.Fatalf("edited include: %q, %v", got, err)
			}
			files[fragment] = original
			compareProducts(t, want, p.products(t, filepath.Join(build(true), "fazel-bin")))
			// A branch may rename a nested fragment. Each fresh worker has
			// only the fragment selected by its own include chain.
			const parent = "deps/tools.MODULE.bazel"
			const renamed = "deps/other.MODULE.bazel"
			tools := files[parent]
			files[parent] = strings.Replace(tools, "source.MODULE", "other.MODULE", 1)
			files[renamed] = strings.Replace(original, "first", "second", 1)
			delete(files, fragment)
			if got, err := os.ReadFile(filepath.Join(build(false), "fazel-bin/rendered")); err != nil || string(got) != "second world\n" {
				t.Fatalf("renamed include: %q, %v", got, err)
			}
			files[parent], files[fragment] = tools, original
			delete(files, renamed)
			compareProducts(t, want, p.products(t, filepath.Join(build(true), "fazel-bin")))
			for _, tc := range []struct{ src, want string }{
				{`include("//deps:tools.MODULE.bazel")`, "include() cycle"},
				{`include("//deps:bad.bzl")`, "invalid include label"},
				{`include("//missing:file.MODULE.bazel")`, "no BUILD file"},
				{`include(path)`, "literal label"},
				{`local_path_override(module_name="templates", path=path)`, "undefined: path"},
			} {
				files[fragment] = tc.src
				cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+t.TempDir(), "--remote-cache="+remote.URL, "//:render")
				cmd.Dir = checkout()
				if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(tc.want)) {
					t.Fatalf("%s: want %q, got %v: %s", tc.src, tc.want, err, log)
				}
			}
		})
	}
}

func TestSingleVersionOverride(t *testing.T) {
	s := setup(t)
	registry, dist := t.TempDir(), t.TempDir()
	add := registryWriter(t, registry, dist)
	add("shared", "1.0", "", map[string]string{
		"BUILD": `exports_files(["value"])`, "value": "pinned\n",
	})
	// aspect_bazel_lib 2.22.5 overrides its own external_test_repo. Neither
	// that dev-only checkout nor an override of a real dep applies here.
	const deps = `bazel_dep(name="shared", version="3.0")
# end
bazel_dep(name="external_test_repo", version="0.0.0", dev_dependency=True)
local_path_override(module_name="external_test_repo", path="./lib/tests/external_test_repo")
local_path_override(module_name="shared", path="./unused")
# Protobuf 36.2 pins unpublished development dependencies to archives.
bazel_dep(name="rules_fuzzing", version="0.5.3", dev_dependency=True)
archive_override(
    module_name="rules_fuzzing",
    integrity="sha256-CCdEIsQ4NBbfX5gpQ+QNWBQfdJwJAIu3gEQO7OaxE+Q=",
    strip_prefix="rules_fuzzing-0.5.3",
    urls=["https://github.com/bazelbuild/rules_fuzzing/archive/v0.5.3.tar.gz"],
)
git_override(module_name="dev_git", remote="https://example.invalid/dev", commit="abcd")
multiple_version_override(module_name="dev_multi", versions=["1.0", "2.0"])
`
	add("bridge", "0.9", deps, nil)
	// Neither requested version of shared exists. The root pin must take
	// effect before reading metadata, even through an aliased transitive dep.
	add("bridge", "1.0", deps, map[string]string{
		"BUILD":       `alias(name="via", actual="@renamed//:value", visibility=["//visibility:public"])`,
		"js/BUILD":    "",
		"js/defs.bzl": "MESSAGE = \"before\"\n",
	})
	checkout := func(message string) string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": fmt.Sprintf(`module(name="demo")
bazel_dep(name="shared", version="2.0")
bazel_dep(name="missing", version="9.0", repo_name=None)
bazel_dep(name="bridge", version="1.0", repo_name=None)
bazel_dep(name="bridge", version="0.9", repo_name="rules")
single_version_override(module_name="shared", version="1.0", registry="file://%[1]s")
single_version_override(module_name="bridge", registry="file://%[1]s",
    patches=["//:fix.patch"], patch_strip=1, patch_cmds=["echo 'RESULT = MESSAGE + \"-ok\"' >> js/defs.bzl"])`, registry),
			"BUILD": `load("@rules//js:defs.bzl", "RESULT")
exports_files(["fix.patch"])
genrule(name="copy", srcs=["@shared//:value","@rules//:via"], outs=["out"],
    cmd="echo " + RESULT + " > $@; cat $(SRCS) >> $@")`,
			"fix.patch": fmt.Sprintf(`diff --git a/MODULE.bazel b/MODULE.bazel
--- a/MODULE.bazel
+++ b/MODULE.bazel
@@ -2,2 +2,2 @@
-bazel_dep(name="shared", version="3.0")
+bazel_dep(name="shared", version="3.0", repo_name="renamed")
 # end
diff --git a/js/defs.bzl b/js/defs.bzl
--- a/js/defs.bzl
+++ b/js/defs.bzl
@@ -1 +1 @@
-MESSAGE = "before"
+MESSAGE = "%s"
`, message),
		})
		return dir
	}
	p := project{"Version override", "MODULE_OVERRIDE", []string{"//:copy"}, 1}
	ref := s.bazel(t, checkout("after"), append([]string{"--distdir=" + dist}, p.bazelTargets()...)...)
	want := p.products(t, ref)
	t.Setenv("BAZEL_DISTDIR", dist)
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	for _, warm := range []bool{false, true} {
		dir := checkout("after")
		st := s.build(t, dir, t.TempDir(), "--remote-cache="+remote.URL, "--remote-upload", "//:copy")
		if st.Hit != warm || st.Restored != p.expectedHits(warm) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
	dir := checkout("edited")
	st := s.build(t, dir, t.TempDir(), "--remote-cache="+remote.URL, "//:copy")
	got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/out"))
	if err != nil || st.Hit || st.Executed != 1 || string(got) != "edited-ok\npinned\n" {
		t.Fatalf("after patch edit: %q %+v: %v", got, st, err)
	}
}

func TestCompatibilityLevels(t *testing.T) {
	s := setup(t)
	registry, dist := t.TempDir(), t.TempDir()
	add := registryWriter(t, registry, dist)
	// Like swift_argument_parser, the first consumer allows an upgrade
	// across a compatibility boundary. Only the other consumer requires it.
	add("common", "1.0", "", nil)
	add("common", "2.0", "", map[string]string{
		"BUILD": `exports_files(["text"])`, "text": "selected\n",
	})
	add("bridge", "1.0", `bazel_dep(name="common",version="2.0")`, map[string]string{"BUILD": ""})
	writeWorkspace(t, registry, map[string]string{
		"modules/common/2.0/MODULE.bazel": `module(name="common",version="2.0",compatibility_level=1)`,
	})
	checkout := func(maxLevel int) string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": fmt.Sprintf(`module(name="demo")
bazel_dep(name="common", version="1.0", max_compatibility_level=%d)
bazel_dep(name="bridge", version="1.0")`, maxLevel),
			"BUILD": `genrule(name="copy", srcs=["@common//:text"], outs=["out"], cmd="cat $< > $@")`,
		})
		return dir
	}
	p := project{"Compatibility levels", "MODULE_LEVELS", []string{"//:copy"}, 1}
	ref := s.bazel(t, checkout(1), append([]string{"--registry=file://" + registry, "--distdir=" + dist}, p.bazelTargets()...)...)
	t.Setenv("BAZEL_REGISTRY", registry)
	t.Setenv("BAZEL_DISTDIR", dist)
	t.Setenv("FAZEL_BAZEL_TOOLS", "")
	dir, local := checkout(1), t.TempDir()
	s.build(t, dir, local, "//:copy")
	compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(dir, "fazel-bin")))
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
	cmd.Dir = checkout(0)
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("compatibility level")) {
		t.Fatalf("expected incompatible versions: %v %s", err, log)
	}
}

func TestRegistrySelection(t *testing.T) {
	s := setup(t)
	registry, dist := t.TempDir(), t.TempDir()
	t.Setenv("BAZEL_REGISTRY", registry)
	t.Setenv("BAZEL_DISTDIR", dist)
	t.Setenv("FAZEL_BAZEL_TOOLS", "")
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	addModule := registryWriter(t, registry, dist)
	addModule("common", "1.2", "", nil)
	// rules_python 2.5.2 declares these CLI aliases. Discovery must not load
	// the flag package, which isn't present in this archive.
	const commonDeps = `bazel_dep(name="unused",version="1",dev_dependency=True)
flag_alias(name="python_path", starlark_flag="//python/config_settings:python_path")
flag_alias(name="build_python_zip", starlark_flag="//python/config_settings:build_python_zip")`
	addModule("common", "1.10", commonDeps, map[string]string{
		"BUILD": `exports_files(["text"])`, "text": "v1.10\n",
	})
	bridge := func(command string) {
		addModule("bridge", "1", `bazel_dep(name="common",version="1.10",repo_name="shared")`, map[string]string{
			"BUILD":    `alias(name="via",actual="@shared//:text",visibility=["//visibility:public"])`,
			"copy.bzl": fmt.Sprintf("COPY = %q", command),
		})
	}
	bridge("cat $(SRCS) > $@")
	checkout := func() string {
		t.Helper()
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `module(name="demo")
bazel_dep(name="common", version="1.2")
bazel_dep(name="bridge", version="1")`,
			"BUILD": `load("@bridge//:copy.bzl", "COPY")
genrule(name="copy",srcs=["@common//:text","@bridge//:via","suffix"],outs=["out"],cmd=COPY)`,
			"suffix": "",
		})
		return dir
	}
	build := func(local string, warm bool, want string) {
		t.Helper()
		dir := checkout()
		st := s.build(t, dir, local, "--remote-cache="+remote.URL, "--remote-upload", "//:copy")
		data, err := os.ReadFile(filepath.Join(dir, "fazel-bin", "out"))
		if err != nil || string(data) != want || st.Hit != warm || (st.Executed == 0) != warm {
			t.Fatalf("expected %q warm=%v, got %q %+v: %v", want, warm, data, st, err)
		}
	}
	build(t.TempDir(), false, "v1.10\n")
	// Only common supplies an action input. The remote worker can skip
	// bridge's archive, but replacing its registry pin must reload copy.bzl.
	if err := os.Remove(filepath.Join(dist, "bridge-1.tar")); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	build(local, true, "v1.10\n")
	bridge("sed 's/^v1[.]10/updated/' $(SRCS) > $@")
	build(local, false, "updated\n")
	addModule("common", "1.10", commonDeps, map[string]string{"BUILD": `exports_files(["text"])`, "text": "replacement\n"})
	build(local, false, "replacement\n")
	// An overlay can replace an existing member without changing the tarball.
	// A worker with only the remote graph needs the archive on an action miss.
	const dir = "modules/common/1.10/"
	src, err := os.ReadFile(filepath.Join(registry, dir, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	const text = "overlaid\n"
	digest := sha512.Sum384([]byte(text))
	archive, err := os.ReadFile(filepath.Join(dist, "common-1.10.tar"))
	if err != nil {
		t.Fatal(err)
	}
	pin := sha512.Sum512(archive)
	var metadata map[string]any
	if err := json.Unmarshal(src, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata["integrity"] = "sha512-" + base64.StdEncoding.EncodeToString(pin[:])
	metadata["overlay"] = map[string]string{"text": "sha384-" + base64.StdEncoding.EncodeToString(digest[:])}
	// A worker restoring the graph may not have the release in its distdir.
	// Use a local TLS origin so the real download path runs in the Nix sandbox.
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/common-1.10.tar":
			http.Redirect(w, r, "/asset", http.StatusFound)
		case "/asset":
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	writeWorkspace(t, registry, map[string]string{"ca.pem": string(cert)})
	t.Setenv("SSL_CERT_FILE", filepath.Join(registry, "ca.pem"))
	metadata["url"] = origin.URL + "/common-1.10.tar"
	src, err = json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, registry, map[string]string{
		dir + "overlay/text": text,
		dir + "source.json":  string(src),
	})
	build(local, false, text)
	// A flat distdir can contain another module's archive with the same
	// basename. Its members must not survive a retry from another source.
	writeArchive(t, dist, "common-1.10.tar", map[string]string{"wrong": "foreign"})
	worker := t.TempDir()
	if st := s.build(t, checkout(), worker, "--repository_disable_download", "--remote-cache="+remote.URL, "//:copy"); !st.Hit || st.Restored != 1 {
		t.Fatalf("offline worker should restore the cached overlay result: %+v", st)
	}
	edited := func(suffix string) string {
		dir := checkout()
		writeWorkspace(t, dir, map[string]string{"suffix": suffix})
		return dir
	}
	offline := exec.CommandContext(t.Context(), s.binary, "build", "--repository_disable_download", "--cache-dir="+worker, "--remote-cache="+remote.URL, "//:copy")
	offline.Dir = edited("first edit\n")
	if log, err := offline.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("repository downloads disabled")) {
		t.Fatalf("expected missing offline input: %v %s", err, log)
	}
	fetch := exec.CommandContext(t.Context(), s.binary, "build", "--progress", "--stats", "--cache-dir="+worker, "--remote-cache="+remote.URL, "//:copy")
	fetch.Dir = offline.Dir
	var progress bytes.Buffer
	fetch.Stderr = &progress
	out, err := fetch.Output()
	var st stats
	if err != nil || json.Unmarshal(out, &st) != nil || !st.Hit || st.Executed != 1 {
		t.Fatalf("first miss with progress: %v %s %s", err, out, &progress)
	}
	if !bytes.Contains(progress.Bytes(), []byte("Fetching registry common-1.10.tar")) ||
		!bytes.Contains(progress.Bytes(), fmt.Appendf(nil, "Fetched registry common-1.10.tar (%.1f KiB)", float64(len(archive))/1024)) ||
		bytes.ContainsAny(progress.Bytes(), "\r\x1b") {
		t.Fatalf("expected plain download progress on stderr: %q", &progress)
	}
	if got, err := os.ReadFile(filepath.Join(fetch.Dir, "fazel-bin/out")); err != nil || string(got) != text+"first edit\n" {
		t.Fatalf("restored overlay: %q %v", got, err)
	}
	if leaked, err := filepath.Glob(filepath.Join(worker, "repositories/*/wrong")); err != nil || len(leaked) != 0 {
		t.Fatalf("foreign archive members survived retry: %v %v", leaked, err)
	}
	// A corrupt local download is replaced only after the new bytes pass
	// the registry pin. A fresh worker can then build with downloads off.
	downloads, err := os.ReadDir(filepath.Join(worker, "registry"))
	if err != nil || len(downloads) != 1 {
		t.Fatalf("expected one registry download: %v %v", downloads, err)
	}
	download := filepath.Join(worker, "registry", downloads[0].Name())
	if err := os.WriteFile(download, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(worker, "repositories")); err != nil {
		t.Fatal(err)
	}
	s.build(t, edited("repair\n"), worker, "//:copy")
	if data, err := os.ReadFile(download); err != nil || !bytes.Equal(data, archive) {
		t.Fatalf("registry repair: %v", err)
	}
	origin.Close()
	if err := os.RemoveAll(filepath.Join(worker, "repositories")); err != nil {
		t.Fatal(err)
	}
	if st := s.build(t, edited("second edit\n"), worker, "--repository_disable_download", "//:copy"); !st.Hit || st.Executed != 1 {
		t.Fatalf("offline restore from downloaded archive: %+v", st)
	}
	// The first miss must verify the compressed bytes even when the
	// overlay masks the changed file.
	writeArchive(t, dist, "common-1.10.tar", map[string]string{"text": "modified"})
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+t.TempDir(), "--remote-cache="+remote.URL, "//:copy")
	cmd.Dir = edited("third edit\n")
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("SHA-512 mismatch")) {
		t.Fatalf("expected corrupt archive rejection: %v %s", err, log)
	}
	writeWorkspace(t, dist, map[string]string{dir + "common-1.10.tar": string(archive)})
	if st := s.build(t, edited("scoped\n"), t.TempDir(), "--repository_disable_download", "//:copy"); st.Executed != 1 {
		t.Fatalf("expected scoped distdir input: %+v", st)
	}
	writeWorkspace(t, registry, map[string]string{dir + "overlay/text": "corrupted\n"})
	cmd = exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
	cmd.Dir = checkout()
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("SHA-384 mismatch")) {
		t.Fatalf("expected corrupt overlay rejection: %v %s", err, log)
	}
}

// Gazelle grants internal Go packages to sibling modules. The extension's
// names differ from the root's imports, and not every grantee is needed.
func TestSiblingVisibility(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="platforms", version="1.1.0")
mods = use_extension("//:modules.bzl", "mods")
use_repo(mods, exporter="otlptracehttp", core="otel")`,
		"BUILD": `genrule(name="build", srcs=["@exporter//internal/observ:observ"], outs=["report"], cmd="cat $(SRCS) > $@")
filegroup(name="denied", srcs=["@core//internal/global:global"])`,
		"modules.bzl": `def _repo(ctx):
    if ctx.attr.kind == "otel":
        ctx.file("internal/global/BUILD", """
filegroup(name="global", srcs=["state"], visibility=["//:__subpackages__", "@unused//:__subpackages__", "@otlptracehttp//:__subpackages__"])
exports_files(["specific"], visibility=["@otlptracehttp//internal/observ:__pkg__"])
exports_files(["tree"], visibility=["@otlptracehttp//internal:__subpackages__"])
""")
        for f in ["state", "specific", "tree"]:
            ctx.file("internal/global/" + f, f)
    elif ctx.attr.kind == "otlptracehttp":
        ctx.file("internal/observ/BUILD", """
filegroup(name="observ", srcs=["@otel//internal/global:global", "@otel//internal/global:specific", "@otel//internal/global:tree"],
          visibility=["//visibility:public"])
""")
        for pkg, src in [("internal/observ/child", "specific"), ("internal2", "tree")]:
            ctx.file(pkg + "/BUILD", 'filegroup(name="denied", srcs=["@otel//internal/global:%s"], visibility=["//visibility:public"])' % src)
    else:
        fail("visibility lookup fetched an unused module")

_module = repository_rule(implementation=_repo, attrs={"kind":attr.string()})
def _impl(ctx):
    for name in ["otel", "otlptracehttp", "unused"]:
        _module(name=name, kind=name)
mods = module_extension(implementation=_impl)`,
	}
	ref := t.TempDir()
	writeWorkspace(t, ref, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:build")...)
	p := project{name: "sibling visibility", count: 1}
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	for _, version := range []string{"9.3.3", ""} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir, local := t.TempDir(), t.TempDir()
		writeWorkspace(t, dir, files)
		s.build(t, dir, local, "//:build")
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		for _, target := range []string{"//:denied", "@exporter//internal/observ/child:denied", "@exporter//internal2:denied"} {
			cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, target)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "is not visible to") {
				t.Fatalf("%s: expected visibility failure, got %v: %s", target, err, out)
			}
		}
	}
}

// Identical tags from different use_extension calls retain their dev status.
func TestExtensionDevDependency(t *testing.T) {
	s := setup(t)
	checkout := func(regular bool) string {
		dir := t.TempDir()
		module := `module(name = "demo")
dev = use_extension("//:ext.bzl", "ext", dev_dependency = True)
dev.tool()
use_repo(dev, "report")
`
		if regular {
			module += `normal = use_extension("//:ext.bzl", "ext")
normal.tool()
`
		}
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": module,
			"BUILD":        `genrule(name="report", srcs=["@report//:tags"], outs=["out"], cmd="cat $< > $@")`,
			"ext.bzl": `def _repo(ctx):
    ctx.file("BUILD", 'exports_files(["tags"])')
    ctx.file("tags", ctx.attr.value)

_report = repository_rule(implementation=_repo, attrs={"value": attr.string()})

def _impl(ctx):
    flags = [ctx.is_dev_dependency(tag) for m in ctx.modules for tag in m.tags.tool]
    manifest = ctx.path("config").get_child("tags.json")
    ctx.file(manifest, "draft", executable = False)
    if ctx.read(manifest) != "draft":
        fail("missing draft")
    ctx.file("config/tags.json", json.encode([ctx.root_module_has_non_dev_dependency, flags]))
    result = ctx.execute(["cat", manifest])
    if result.return_code:
        fail(result.stderr)
    _report(name="report", value=result.stdout)
    return ctx.extension_metadata(root_module_direct_deps=[], root_module_direct_dev_deps="all")

ext = module_extension(implementation=_impl, tag_classes={"tool": tag_class()})`,
		})
		return dir
	}
	local := t.TempDir()
	p := project{name: "extension tags", count: 1}
	for _, regular := range []bool{true, false} {
		ref := s.bazel(t, checkout(regular), append(moduleFlags(), "//:report")...)
		dir := checkout(regular)
		s.build(t, dir, local, "//:report")
		compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

func TestExtensionMetadata(t *testing.T) {
	s := setup(t)
	dir, disk := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
mt = use_extension("//:extension.bzl", "tools")
use_repo(mt, alias="multitool")`,
		"BUILD": `filegroup(name="tools", srcs=["@alias//:data"])`,
	})
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		for _, tc := range []struct{ deps, dev, want string }{
			{`("multitool", "unused")`, `[]`, ""},
			{`["multitool"]`, `["multitool"]`, "entry 'multitool' is also in root_module_direct_deps"},
			{`["multitool", "multitool"]`, `[]`, "duplicate entry"},
			{`"all"`, `["multitool"]`, "must be an empty list"},
			{`None`, `[]`, "must both be specified"},
			{`["alias"]`, `[]`, "not generated by the extension: alias"},
			{`[]`, `["multitool"]`, "no usages with dev_dependency = True"},
			{`"all"`, `[]`, ""},
		} {
			writeWorkspace(t, dir, map[string]string{"extension.bzl": fmt.Sprintf(`def _repo(ctx):
    if ctx.attr.name.endswith("unused"):
        fail("metadata materialized an unrequested repository")
    ctx.file("BUILD", 'exports_files(["data"])')
    ctx.file("data", "ok")
_tool = repository_rule(implementation=_repo)
def _impl(ctx):
    meta = ctx.extension_metadata(root_module_direct_deps=%s, root_module_direct_dev_deps=%s)
    _tool(name="multitool")
    _tool(name="unused")
    return meta
tools = module_extension(implementation=_impl)`, tc.deps, tc.dev)})
			cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+disk, "//:tools")
			cmd.Dir = dir
			if log, err := cmd.CombinedOutput(); (err == nil) != (tc.want == "") || !bytes.Contains(log, []byte(tc.want)) {
				t.Fatalf("version=%q %+v: %v %s", version, tc, err, log)
			}
		}
	}
}

func TestExtensionFactsCache(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
tools = use_extension("//:ext.bzl", "tools")
use_repo(tools, "data")`,
		"BUILD": `genrule(name="result", srcs=["@data//:value"], outs=["copy"], cmd="cat $(SRCS) > $@")`,
		"ext.bzl": `def _repo(ctx):
    ctx.file("BUILD", 'exports_files(["value"])')
    ctx.file("value", ctx.attr.value)
repo = repository_rule(implementation=_repo, attrs={"value":attr.string()})
def _impl(ctx):
    value = ctx.facts.get("version", "empty")
    if value == "read":
        value = ctx.read(Label("//:MODULE.bazel.lock"))
    repo(name="data", value=value)
tools = module_extension(implementation=_impl)`,
	})
	// Each worker can only reuse graphs and results from the HTTP cache.
	build := func(lock, want string, hit bool) {
		t.Helper()
		if lock != "" {
			writeWorkspace(t, dir, map[string]string{"MODULE.bazel.lock": lock})
		}
		st := s.build(t, dir, t.TempDir(), "--remote-cache="+remote.URL, "--remote-upload", "//:result")
		got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/copy"))
		if err != nil || string(got) != want || st.Hit != hit || hit && (st.Evaluations != 0 || st.Restored != 1) {
			t.Fatalf("want %q, hit=%v; got %q: %+v %v", want, hit, got, st, err)
		}
	}
	// Start with two versions that need no lockfile lookup. Adding the
	// facts read must keep both graphs reachable from a fresh worker.
	ext := filepath.Join(dir, "ext.bzl")
	const readFacts = `ctx.facts.get("version", "empty")`
	editArchiveSource(t, ext, readFacts, `"original"`)
	build("", "original", false)
	editArchiveSource(t, ext, `"original"`, `"edited"`)
	build("", "edited", false)
	editArchiveSource(t, ext, `"edited"`, readFacts)
	build("", "empty", false)
	editArchiveSource(t, ext, readFacts, `"original"`)
	build("", "original", true)
	editArchiveSource(t, ext, `"original"`, `"edited"`)
	build("", "edited", true)
	editArchiveSource(t, ext, `"edited"`, readFacts)
	build(`{"facts":{"//:other.bzl%tools":{"version":"unused"}}}`, "empty", true)
	const locked = `{"facts":{"//:ext.bzl%tools":{"version":"locked"}}}`
	build(locked, "locked", false)
	build(`{"facts":{}}`, "empty", true)
	build(locked, "locked", true)
	const versioned = `{"factsVersions":{"//:ext.bzl%tools":1},"facts":{"//:ext.bzl%tools":{"version":"locked"}}}`
	build(versioned, "empty", true) // undeclared facts_version defaults to zero
	for _, n := range []int{1, 2} {
		lock := fmt.Sprintf(`{"facts":{"//:ext.bzl%%tools":{"version":"read"}},"other":%d}`, n)
		build(lock, lock, false)
	}
	build(locked, "locked", true) // this branch never reads the whole lock
	editArchiveSource(t, ext, "implementation=_impl)", "implementation=_impl, facts_version=1)")
	build(locked, "empty", false)
	build(`{"facts":{"//:ext.bzl%tools":{"version":"ignored"}}}`, "empty", true)
	build(versioned, "locked", false)
	build(locked, "empty", true)
	build(versioned, "locked", true)
	for _, tc := range []struct{ value, want string }{
		{"-1", "facts_version must be non-negative"},
		{"2147483648", "out of range"},
		{`"1"`, "got string"},
	} {
		editArchiveSource(t, ext, "facts_version=1)", "facts_version="+tc.value+")")
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+t.TempDir(), "//:result")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(tc.want)) {
			t.Fatalf("facts_version=%s: %v %s", tc.value, err, log)
		}
		editArchiveSource(t, ext, "facts_version="+tc.value+")", "facts_version=1)")
	}
}

// A remote graph hit must reconstruct the generated sources for hashing.
// Both transitive module tags and the generator are analysis inputs.
func TestExtensionCache(t *testing.T) {
	s := setup(t)
	p := extensionProjects[0]
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	build := func(dir, local string, warm bool, edition, heading string) {
		t.Helper()
		st := s.build(t, dir, local, "--remote-cache="+remote.URL, "--remote-upload", "//:all")
		want := heading + ": hamlet\nEdition: 2005.1\n" + heading + ": the_great_gatsby\nEdition: " + edition + "\n"
		got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/books"))
		if err != nil || string(got) != want || st.Hit != warm || st.Executed+st.Restored != 1 || (st.Restored == 1) != warm {
			t.Fatalf("want %q, warm=%v; got %q: %+v %v", want, warm, got, st, err)
		}
	}
	dir := p.checkout(t)
	build(dir, t.TempDir(), false, "2020.5", "Book Name")
	local := t.TempDir()
	dir = p.checkout(t)
	build(dir, local, true, "2020.5", "Book Name")
	replace := func(name, before, after string) {
		t.Helper()
		filename := filepath.Join(dir, name)
		data, err := os.ReadFile(filename)
		if err != nil || !bytes.Contains(data, []byte(before)) {
			t.Fatalf("missing %q in %s: %v", before, filename, err)
		}
		if err := os.WriteFile(filename, bytes.ReplaceAll(data, []byte(before), []byte(after)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	replace("lib_b/MODULE.bazel", "2020.5", "2025.1")
	build(dir, local, false, "2025.1", "Book Name")
	replace("../utils/librarian/librarian.py", "Book Name:", "Title:")
	build(dir, local, false, "2025.1", "Title")
}

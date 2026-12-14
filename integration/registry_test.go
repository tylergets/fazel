package integration_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"fazel/internal/cache"
)

func writeArchive(t *testing.T, dist, name string, files map[string]string) [32]byte {
	t.Helper()
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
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
		"pkg/BUILD":     `exports_files(["data"])`,
		"pkg/data":      "original\n",
		"pkg/WORKSPACE": `workspace(name="assets")`,
	}
	sum := writeArchive(t, dist, "sample.tar", files)
	checkout := func(digest [32]byte) string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": fmt.Sprintf(`workspace(name="demo")
load("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")
http_archive(name="assets", urls=["https://example.invalid/sample.tar"], strip_prefix="pkg", sha256="%x")`, digest),
			"BUILD": `genrule(name="read",srcs=["@assets//:data"],outs=["result"],cmd="cat $< > $@")`,
		})
		return dir
	}
	p := project{name: "archive", count: 1}
	ref := s.bazel(t, checkout(sum), "--distdir="+dist, "//:read")
	want := p.products(t, ref)
	t.Setenv("BAZEL_DISTDIR", dist)
	runBuild := func(digest [32]byte, message string) {
		t.Helper()
		dir := checkout(digest)
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:read")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(message)) {
			t.Fatalf("want %s: %v %s", message, err, log)
		}
	}
	files["pkg/../escape"] = "unexpected"
	bad := writeArchive(t, dist, "sample.tar", files)
	runBuild(sum, "SHA-256 mismatch")
	runBuild(bad, "invalid archive member")
	delete(files, "pkg/../escape")
	sum = writeArchive(t, dist, "sample.tar", files)
	dir := checkout(sum)
	s.build(t, dir, local, "//:read")
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
}

func TestDirectRepoRules(t *testing.T) {
	s := setup(t)
	dist := t.TempDir()
	sum := writeArchive(t, dist, "sample.tar", map[string]string{"data": "from archive\n"})
	p := project{"Direct repository rules", "MODULE_DIRECT", []string{"//:read"}, 1}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": fmt.Sprintf(`module(name="demo")
archive = use_repo_rule("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")
archive(name="assets", url="https://example.invalid/sample.tar", sha256="%x",
        build_file_content='filegroup(name="assets", srcs=["data"], visibility=["//visibility:public"])')
generate = use_repo_rule("//:local.bzl", "generate")
generate(name="first")
generate(name="second")`, sum),
			"local.bzl": `def _generate(ctx):
    ctx.file("BUILD", 'exports_files(["name"])')
    ctx.file("name", ctx.name + "\n")
generate = repository_rule(implementation=_generate)`,
			"BUILD": `genrule(name="read", srcs=["@assets","@first//:name","@second//:name"],
    outs=["result"], cmd="cat $(SRCS) > $@")`,
		})
		return dir
	}
	ref := s.bazel(t, checkout(), append([]string{"--distdir=" + dist}, p.bazelTargets()...)...)
	want := p.products(t, ref)
	t.Setenv("BAZEL_DISTDIR", dist)
	cache := t.TempDir()
	for _, warm := range []bool{false, true} {
		dir := checkout()
		st := s.build(t, dir, cache, p.targets...)
		if st.Hit != warm || st.Restored != p.expectedHits(warm) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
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
	addModule := func(name, version, deps string, files map[string]string) {
		t.Helper()
		dir := "modules/" + name + "/" + version + "/"
		mod := fmt.Sprintf("module(name=%q,version=%q)\n%s", name, version, deps)
		writeWorkspace(t, registry, map[string]string{dir + "MODULE.bazel": mod})
		if files == nil {
			return
		} // A losing version needs metadata only.
		filename := name + "-" + version + ".tar"
		sum := writeArchive(t, dist, filename, files)
		src := fmt.Sprintf(`{"url":"https://example.invalid/%s","integrity":"sha256-%s"}`, filename, base64.StdEncoding.EncodeToString(sum[:]))
		writeWorkspace(t, registry, map[string]string{dir + "source.json": src})
	}
	addModule("common", "1.2", "", nil)
	const commonDeps = `bazel_dep(name="unused",version="1",dev_dependency=True)`
	addModule("common", "1.10", commonDeps, map[string]string{
		"BUILD": `exports_files(["text"])`, "text": "v1.10\n",
	})
	addModule("bridge", "1", `bazel_dep(name="common",version="1.10",repo_name="shared")`, map[string]string{
		"BUILD": `alias(name="via",actual="@shared//:text",visibility=["//visibility:public"])`,
	})
	checkout := func() string {
		t.Helper()
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `module(name="demo")
bazel_dep(name="common", version="1.2")
bazel_dep(name="bridge", version="1")`,
			"BUILD": `genrule(name="copy",srcs=["@common//:text","@bridge//:via"],outs=["out"],cmd="cat $(SRCS) > $@")`,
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
	local := t.TempDir()
	build(local, true, "v1.10\n")
	addModule("common", "1.10", commonDeps, map[string]string{"BUILD": `exports_files(["text"])`, "text": "replacement\n"})
	build(local, false, "replacement\n")
	// An overlay can replace an existing member without changing the tarball.
	// A worker with only the remote graph still needs the overlay's bytes.
	const dir = "modules/common/1.10/"
	src, err := os.ReadFile(filepath.Join(registry, dir, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	const text = "overlaid\n"
	digest := sha256.Sum256([]byte(text))
	var metadata map[string]any
	if err := json.Unmarshal(src, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata["overlay"] = map[string]string{"text": "sha256-" + base64.StdEncoding.EncodeToString(digest[:])}
	src, err = json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, registry, map[string]string{
		dir + "overlay/text": text,
		dir + "source.json":  string(src),
	})
	build(local, false, text)
	build(t.TempDir(), true, text)
	writeWorkspace(t, registry, map[string]string{dir + "overlay/text": "corrupted\n"})
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:copy")
	cmd.Dir = checkout()
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("SHA-256 mismatch")) {
		t.Fatalf("expected corrupt overlay rejection: %v %s", err, log)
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

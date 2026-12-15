package integration_test

import (
	"net/http/httptest"
	"path/filepath"
	"testing"

	"fazel/internal/cache"
)

var conversionProject = project{"double-conversion 3.3.0", "DOUBLE_CONVERSION_SRC", []string{"//:cctest"}, 24}

func checkConversion(t testing.TB, bin string) {
	t.Helper()
	if out := run(t, bin, filepath.Join(bin, "cctest")); string(out) != "Ran 84 tests.\n" {
		t.Fatalf("unexpected cctest result: %s", out)
	}
}

func (s suite) checkConversionCache(t *testing.T, local string, want map[string]fingerprint) {
	p := conversionProject
	server := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer server.Close()
	dir := p.checkout(t)
	st := s.build(t, dir, t.TempDir(), append([]string{"--remote-cache=" + server.URL}, p.buildArgs()...)...)
	if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != p.actions() {
		t.Fatalf("incomplete HTTP restore: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	checkConversion(t, filepath.Join(dir, "fazel-bin"))
	t.Logf("HTTP worker: %d restores, 84 tests passed", st.Restored)

	// Restore the toolchain default against the archive build's cache.
	// The object actions are identical; the link graph and ELF are not.
	p.count--
	dir = p.checkout(t)
	ref := s.bazel(t, p.checkout(t), append([]string{"--dynamic_mode=off"}, p.targets...)...)
	st = s.build(t, dir, local, p.targets...)
	if st.Hit || st.Executed != 1 || st.Restored != 22 {
		t.Fatalf("switching back to object groups: %+v", st)
	}
	compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(dir, "fazel-bin")))
	t.Log("default link: reused 22 objects and relinked once")
}

func TestCCFeatures(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `package(features=["-supports_start_end_lib", "-default_compile_flags"])
cc_library(name="init", srcs=["init.cc"], alwayslink=True, features=["default_compile_flags"])
cc_binary(name="archive", srcs=["main.cc"], deps=[":init"])
cc_binary(name="group", srcs=["main.cc"], deps=[":init"], features=["supports_start_end_lib"])`,
		"init.cc": `extern int value; struct Init { Init() { value = 42; } } init;`,
		"main.cc": `int value; int main() { return value != 42; }`,
	}
	local := t.TempDir()
	for _, flags := range [][]string{nil, {"--features=-supports_start_end_lib", "--features=-default_compile_flags"}} {
		dir, oracle := t.TempDir(), t.TempDir()
		writeWorkspace(t, dir, files)
		writeWorkspace(t, oracle, files)
		args := append(flags, "-c", "opt", "//:archive", "//:group")
		root := s.bazel(t, oracle, append([]string{"--dynamic_mode=off"}, args...)...)
		s.build(t, dir, local, args...)
		p := project{name: "alwayslink", count: 6}
		bin := filepath.Join(dir, "fazel-bin")
		compareProducts(t, p.products(t, root), p.products(t, bin))
		for _, name := range []string{"archive", "group"} {
			run(t, dir, filepath.Join(bin, name))
		}
	}
}

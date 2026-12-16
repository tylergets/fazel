package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

type fixture struct {
	pkg     string
	targets []string
}

var fixtures = []fixture{
	{"literal", []string{"//literal:build"}},
	{"binary", []string{"//binary:build"}},
	{"empty", []string{"//empty:build"}},
	{"ordered", []string{"//ordered:build"}},
	{"groups", []string{"//groups:build"}},
	{"cross", []string{"//cross:build"}},
	{"diamond", []string{"//diamond:build"}},
	{"nested", []string{"//nested:build"}},
	{"escaped", []string{"//escaped:build"}},
	{"multiple", []string{"//multiple:one", "//multiple:two"}},
	{"todo", []string{"//todo:app", "//todo:build"}},
	{"expenses", []string{"//expenses:app", "//expenses:build"}},
	{"site", []string{"//site:app", "//site:build"}},
	{"locales", []string{"//locales:build"}},
	{"release", []string{"//release:build"}},
	{"catalog", []string{"//catalog:build"}},
}

func run(t testing.TB, dir, program string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), program, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s in %s: %v\n%s%s", cmd, dir, err, out, &stderr)
	}
	return out
}

type suite struct{ repo, binary string }

func (s suite) checkout(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "checkout")
	run(t, s.repo, "git", "worktree", "add", "--quiet", "--detach", dir, "HEAD")
	return dir
}

func (s suite) bazel(t *testing.T, dir string, targets ...string) string {
	t.Helper()
	run(t, dir, "bazel", bazelArgs(t.TempDir(), true, targets...)...)
	root, err := filepath.EvalSymlinks(filepath.Join(dir, "bazel-bin"))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

type stats struct {
	Hit         bool  `json:"analysis_hit"`
	Evaluations int   `json:"build_evaluations"`
	Executed    int   `json:"executed_actions"`
	Restored    int   `json:"action_hits"`
	Analysis    int64 `json:"analysis_us"`
	Inputs      int64 `json:"inputs_us"`
	Execution   int64 `json:"execution_us"`
}

func (s suite) build(t testing.TB, dir, local string, args ...string) stats {
	t.Helper()
	cmd := []string{"build", "--stats", "--cache-dir=" + local}
	out := run(t, dir, s.binary, append(cmd, args...)...)
	var st stats
	if err := json.Unmarshal(out, &st); err != nil {
		t.Fatalf("build stats: %v: %s", err, out)
	}
	return st
}

// Model a cache that silently evicts records larger than 1 MiB.
func smallEntryCache(t *testing.T) string {
	t.Helper()
	handler := cache.Store{Dir: t.TempDir()}.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.ContentLength > 1<<20 {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return "--remote-cache=" + server.URL
}

type artifact struct {
	mode fs.FileMode
	data []byte
}

func collect(t testing.TB, root string) map[string]artifact {
	t.Helper()
	files := map[string]artifact{}
	err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s: unexpected file type %v", name, info.Mode())
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		files[rel] = artifact{info.Mode() & 0111, data}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Each fixture owns a disjoint output subtree. Bazel can build all of them
// in one JVM; each Fazel invocation must produce exactly its own subtree.
func compare(t *testing.T, oracle, dir, pkg string) {
	t.Helper()
	want := collect(t, filepath.Join(oracle, pkg))
	bin, err := filepath.EvalSymlinks(filepath.Join(dir, "fazel-bin"))
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, bin)
	if len(want) == 0 {
		t.Fatal("Bazel produced no artifacts")
	}
	for name, ref := range want {
		path := filepath.Join(pkg, name)
		file, ok := got[path]
		if !ok {
			t.Errorf("missing artifact %s", path)
			continue
		}
		delete(got, path)
		if file.mode != ref.mode {
			t.Errorf("%s: executable bits: Bazel %03o, Fazel %03o", path, ref.mode, file.mode)
		}
		if !bytes.Equal(file.data, ref.data) {
			at := 0
			for at < min(len(file.data), len(ref.data)) && file.data[at] == ref.data[at] {
				at++
			}
			t.Errorf("%s differs at byte %d: Bazel %q, Fazel %q", path, at,
				ref.data[at:min(at+50, len(ref.data))], file.data[at:min(at+50, len(file.data))])
		}
	}
	for extra := range got {
		t.Errorf("unexpected artifact %s", extra)
	}
}

func setup(t testing.TB) suite {
	return setupWithCatalog(t, 2)
}

func setupWithCatalog(t testing.TB, departments int) suite {
	t.Helper()
	if os.Getenv("FAZEL_TOOL_PATH") == "" {
		t.Fatal("run with nix develop -c go test -count=1 ./...")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	s := suite{repo: t.TempDir(), binary: filepath.Join(t.TempDir(), "fazel")}
	run(t, "..", "go", "build", "-o", s.binary, "./cmd/fazel")
	if err := os.CopyFS(s.repo, os.DirFS("testdata")); err != nil {
		t.Fatal(err)
	}
	run(t, "..", "python3", "scripts/generate_catalog.py", s.repo, "--departments", fmt.Sprint(departments))
	run(t, s.repo, "git", "init", "-q")
	run(t, s.repo, "git", "add", ".")
	run(t, s.repo, "git", "-c", "user.email=test@example.org", "-c", "user.name=Test", "commit", "-qm", "fixtures")
	return s
}

func allTargets() []string {
	var targets []string
	for _, f := range fixtures {
		targets = append(targets, f.targets...)
	}
	return targets
}

func TestBazelArtifacts(t *testing.T) {
	s := setup(t)
	oracle := s.bazel(t, s.checkout(t), allTargets()...)
	for _, f := range fixtures {
		t.Run(f.pkg, func(t *testing.T) {
			dir := s.checkout(t)
			s.build(t, dir, t.TempDir(), f.targets...)
			compare(t, oracle, dir, f.pkg)
		})
	}
	t.Run("worktrees", func(t *testing.T) {
		s.worktrees(t, oracle)
	})
}

func (s suite) worktrees(t *testing.T, oracle string) {
	local := t.TempDir()
	remote := cache.Store{Dir: t.TempDir()}
	writer := httptest.NewServer(remote.Handler())
	t.Cleanup(writer.Close)
	a := s.checkout(t)
	for _, target := range []string{"//diamond:build", "//ordered:build", "//cross:build", "//nested:build"} {
		s.build(t, a, local, "--remote-cache="+writer.URL, "--remote-upload", target)
	}
	writer.Close()

	t.Run("local_restart", func(t *testing.T) {
		b := s.checkout(t)
		st := s.build(t, b, local, "//diamond:build")
		compare(t, oracle, b, "diamond")
		if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 4 {
			t.Errorf("expected full local reuse, got %+v", st)
		}
	})
	t.Run("remote_restart", func(t *testing.T) {
		reader := httptest.NewServer(remote.Handler())
		defer reader.Close()
		b := s.checkout(t)
		st := s.build(t, b, t.TempDir(), "--remote-cache="+reader.URL, "//diamond:build")
		compare(t, oracle, b, "diamond")
		if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 4 {
			t.Errorf("expected full remote reuse, got %+v", st)
		}
	})
	t.Run("mixed_hits", func(t *testing.T) {
		// Both branches need the restored seed. Neither may see stale
		// checkout contents, and an unchanged rebuild should preserve files.
		dir, disk := s.checkout(t), t.TempDir()
		s.build(t, dir, disk, "//diamond:seed")
		seed := filepath.Join(dir, "fazel-bin/diamond/base")
		if err := os.Remove(seed); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(seed, []byte("oops"), 0555); err != nil {
			t.Fatal(err)
		}
		st := s.build(t, dir, disk, "//diamond:build")
		if st.Executed != 3 || st.Restored != 1 {
			t.Fatalf("expected one restored seed and three new actions: %+v", st)
		}
		compare(t, oracle, dir, "diamond")
		before, err := os.Stat(seed)
		if err != nil {
			t.Fatal(err)
		}
		run(t, dir, s.binary, "gc", "--cache-dir="+disk)
		st = s.build(t, dir, disk, "//diamond:build")
		after, err := os.Stat(seed)
		if err != nil || !os.SameFile(before, after) || st.Restored != 4 {
			t.Fatalf("unchanged seed replaced or cache lost after gc: %+v, %v", st, err)
		}
		compare(t, oracle, dir, "diamond")
	})
	t.Run("dirty", func(t *testing.T) {
		edit := func(dir string) {
			for path, text := range map[string]string{
				"ordered/z.txt":   "changed without committing\n",
				"cross/lib/BUILD": `filegroup(name="message", srcs=["new"], visibility=["//visibility:public"])`,
				"cross/lib/new":   "edited dependency\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0644); err != nil {
					t.Fatal(err)
				}
			}
		}
		ref := s.checkout(t)
		edit(ref)
		changed := s.bazel(t, ref, "//ordered:build", "//cross:build")
		b := s.checkout(t)
		edit(b)
		st := s.build(t, b, local, "//ordered:build")
		compare(t, changed, b, "ordered")
		if !st.Hit || st.Executed != 1 {
			t.Errorf("source edit should reuse analysis only, got %+v", st)
		}
		c := s.checkout(t)
		edit(c)
		server := httptest.NewServer(remote.Handler())
		defer server.Close()
		st = s.build(t, c, local, "--remote-cache="+server.URL, "--remote-upload", "//cross:build")
		compare(t, changed, c, "cross")
		if st.Hit || st.Executed != 1 {
			t.Errorf("transitive BUILD edit should invalidate analysis, got %+v", st)
		}
		for _, disk := range []string{local, t.TempDir()} {
			for _, modified := range []bool{false, true} {
				dir, want := s.checkout(t), oracle
				if modified {
					edit(dir)
					want = changed
				}
				args := []string{"//cross:build"}
				if disk != local {
					args = append([]string{"--remote-cache=" + server.URL}, args...)
				}
				st := s.build(t, dir, disk, args...)
				compare(t, want, dir, "cross")
				if !st.Hit || st.Evaluations != 0 || st.Restored != 1 {
					t.Fatalf("remote=%v modified=%v: %+v", disk != local, modified, st)
				}
			}
		}
	})
	t.Run("new_package_boundary", func(t *testing.T) {
		b := s.checkout(t)
		if err := os.WriteFile(filepath.Join(b, "nested/data/BUILD"), nil, 0644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//nested:build")
		cmd.Dir = b
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "package boundary") {
			t.Fatalf("expected package boundary failure, got %v: %s", err, out)
		}
	})
}

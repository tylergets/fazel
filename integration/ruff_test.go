package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var ruffProject = project{"rules_venv + Ruff 0.17.6", "VENV_RUFF_SRC", []string{"//:lint"}, 4}

func editRuff(t testing.TB, dir string) {
	t.Helper()
	editArchiveSource(t, filepath.Join(dir, "worker/worker.py"), "def paths(files):", "def paths(files: list[str]):")
}

func TestVenvRuff(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := ruffProject
	ref, root := p.checkout(t), t.TempDir()
	bazel := os.Getenv("BAZEL_9")
	args := bazel9Args(root, "build", p.targets...)
	run(t, ref, bazel, args...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	editRuff(t, dir)
	// The HTTP hit didn't need a local Ruff installation. An edit now
	// requires the pinned executable, even with a cached success marker.
	t.Run("bad tool on first miss", func(t *testing.T) {
		omitDistFiles(t, "ruff-", ".tar.gz")
		archive := "ruff-x86_64-unknown-linux-musl.tar.gz"
		writeWorkspace(t, os.Getenv("BAZEL_DISTDIR"), map[string]string{archive: "wrong release"})
		cmd := exec.CommandContext(t.Context(), s.binary, append([]string{"build", "--cache-dir=" + local}, p.targets...)...)
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "checksum mismatch for "+archive) {
			t.Fatalf("expected Ruff pin rejection: %v %s", err, log)
		}
	})
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 1 || st.Restored != 3 {
		t.Fatalf("Python source edit: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	// A successful marker is empty. Prove both tools lint the edited
	// source rather than accepting a marker from an earlier action.
	check := func(workspace, program string, flags ...string) {
		t.Helper()
		writeWorkspace(t, workspace, map[string]string{"worker/worker.py": "print(missing_name)\n"})
		cmd := exec.CommandContext(t.Context(), program, flags...)
		cmd.Dir = workspace
		if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "F821") || !strings.Contains(string(log), "missing_name") {
			t.Fatalf("expected undefined name from Ruff: %v %s", err, log)
		}
	}
	check(ref, bazel, args...)
	check(dir, s.binary, append([]string{"build", "--cache-dir=" + local}, p.targets...)...)
}

func BenchmarkRuff(b *testing.B) {
	benchmarkProjects(b, []project{ruffProject}, `- Reproduce with `+"`./scripts/benchmark.sh --ruff 3`"+`. The [fixture](../integration/venv_ruff)
  registers the upstream Ruff toolchain and a Nix Python runtime. Both
  tools run rules_venv 0.40.0's py_ruff_aspect, target_sources_aspect,
  virtual environment wrapper and Ruff runner with the pinned Linux binary.
- The four products are the launcher, venv configuration, runfiles manifest
  and success marker. Bazel writes three internally and caches the lint
  action. Fazel caches all four. The edit adds a type annotation and reruns
  just Ruff. The marker stays empty on success. TestVenvRuff separately
  checks that an undefined name fails both builds with F821.
- Both tools use eight jobs, offline dependencies and independent disk and
  loopback HTTP caches. Bazel 9.3.3 runs in batch mode with local execution
  and a pre-extracted installation. Same checkout and source edit reuse
  the cold checkout. Fresh checkout uses the warm disk cache. Fresh worker
  starts with an empty disk cache. Tool order alternates. Workspace setup,
  cache seeding and product checks are untimed.
`)
}

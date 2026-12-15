package build

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Recognize only a direct ascent from execroot/<workspace>/bazel-out/...
// to the output base's external/<repo>. A lexical clean of an arbitrary
// relative path would also accept detours through other symlinks.
func linkedRepository(output, target string) string {
	prefix := strings.Repeat("../", strings.Count(output, "/")+2) + "external/"
	repo, ok := strings.CutPrefix(target, prefix)
	if !ok || !validPath(repo) || strings.ContainsAny(repo, "/@") {
		return ""
	}
	return repo
}

func validBin(link string) bool {
	dir, ok := strings.CutPrefix(link, "fazel-out/")
	if !ok {
		return false
	}
	dir, ok = strings.CutSuffix(dir, "/bin")
	return ok && validRepo(dir) && strings.Contains(dir, "-")
}

// Migrate checkouts created before the mode-specific output directories.
// Preserve unrelated outputs, including legacy repository-root links.
func adoptBin() error {
	const old = "fazel-bin"
	const dst = "fazel-out/k8-fastbuild/bin"
	const layout = "fazel-out/.layout/execroot/_main/bazel-out/main/bin"
	info, err := os.Lstat(old)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(old)
		if err != nil {
			return err
		}
		switch {
		case validBin(link):
			return nil
		case link == layout:
			return exposeBin(dst, layout)
		default:
			return fmt.Errorf("unexpected output directory link %s -> %s", old, link)
		}
	}
	if !info.IsDir() {
		return fmt.Errorf("expected output directory at %s", old)
	}
	lock, err := os.Open(old)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return exposeBin(old, dst)
}

// Only configurations with repository-root links need Bazel's physical
// directory depth. Keep the conventional checkout paths as convenience
// links, and keep the actual repository bytes in the shared local cache.
func (e *executor) prepareRepoLinks() error {
	const base = "fazel-out/.layout"
	if err := os.MkdirAll(base, 0755); err != nil {
		return err
	}
	lock, err := os.Open(base)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	for output, repo := range e.repoLinks {
		cfg, rel, ok := strings.Cut(strings.TrimPrefix(output, "bazel-out/"), "/bin/")
		r := e.repos[repo]
		if !ok || !strings.HasPrefix(output, "bazel-out/") || !validRepo(cfg) || !validTargetName(rel) ||
			!validPath(repo) || strings.ContainsAny(repo, "/@") || r == nil || r.localRoot == "" {
			return fmt.Errorf("invalid repository link %s -> %s", output, repo)
		}
		root, err := filepath.Abs(r.localRoot)
		if err != nil {
			return err
		}
		if err := publishSymlink(root, filepath.Join(base, "external", repo)); err != nil {
			return err
		}
		public := filepath.Join("fazel-out", cfg, "bin")
		if cfg == "k8-fastbuild" {
			cfg = "main" // preserve existing .layout trees
		}
		physical := filepath.Join(base, "execroot/_main/bazel-out", cfg, "bin")
		if err := exposeBin(public, physical); err != nil {
			return err
		}
	}
	return nil
}

func exposeBin(public, physical string) error {
	link, err := filepath.Rel(filepath.Dir(public), physical)
	if err != nil {
		return err
	}
	if dest, err := os.Readlink(public); err == nil {
		if dest != link {
			return fmt.Errorf("unexpected output directory link %s -> %s", public, dest)
		}
		return os.MkdirAll(physical, 0755)
	}
	if err := os.MkdirAll(filepath.Dir(public), 0755); err != nil {
		return err
	}
	info, err := os.Lstat(public)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(physical, 0755); err != nil {
			return err
		}
		return os.Symlink(link, public)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected output directory at %s", public)
	}
	// Move an existing bin directory intact, without a window in which
	// readers lose its files or concurrent publishers lose their writes.
	if err := os.MkdirAll(filepath.Dir(physical), 0755); err != nil {
		return err
	}
	return relocateBin(public, physical, link)
}

func (e *executor) executionDir(base string) (string, error) {
	if len(e.repoLinks) == 0 {
		return base, nil
	}
	// Execution sees only the declared, staged inputs, never the cache.
	err := os.Symlink("execroot/_main/external", filepath.Join(base, "external"))
	return filepath.Join(base, "execroot", "_main"), err
}

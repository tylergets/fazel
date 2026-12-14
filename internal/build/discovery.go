package build

import (
	"errors"
	"os"
	"path"
	"slices"
	"strings"

	"fazel/internal/cache"
)

// Bazel 7's .bazelignore contains literal workspace-relative directory
// prefixes, one per line. A change can affect globs even for explicit targets.
func (a *analyzer) readIgnore() (string, error) {
	data, err := os.ReadFile(".bazelignore")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	a.ignored = make(map[string]bool)
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" && line[0] != '#' {
			a.ignored[path.Clean(line)] = true
		}
	}
	return cache.Digest(data), nil
}

func (a *analyzer) ignoredPackage(pkg string) bool {
	if len(a.ignored) == 0 || strings.HasPrefix(pkg, "external/") {
		return false
	}
	for pkg != "" && pkg != "." {
		if a.ignored[pkg] {
			return true
		}
		pkg = path.Dir(pkg)
	}
	return false
}

// Scan a level at a time so the worker count stays bounded even on a wide
// tree. Use the listing to skip both failed BUILD opens in non-packages.
// Sort only the package names; file order does not affect the target set.
func (a *analyzer) discover(base string) ([]string, error) {
	if a.progress != nil {
		defer a.progress.Activity("Finding packages in " + base)()
	}
	if a.ignoredPackage(base) || workspaceOutput(path.Base(base)) {
		return nil, nil
	}
	var packages []string
	dirs := []string{base}
	for len(dirs) > 0 {
		type result struct {
			children []string
			build    *packageFile
		}
		results := make([]result, len(dirs))
		err := parallelInputs(len(dirs), min(a.opts.Jobs, 8), func(i int) error {
			dir := dirs[i]
			f, err := os.Open(a.graph.Repositories.sourcePath(dir))
			if err != nil {
				return err
			}
			entries, err := f.ReadDir(-1)
			f.Close()
			if err != nil {
				return err
			}
			r := &results[i]
			hasBuild := false
			for _, entry := range entries {
				name := entry.Name()
				if name == "BUILD.bazel" || name == "BUILD" {
					hasBuild = true
				}
				if entry.IsDir() && !workspaceOutput(name) {
					child := path.Join(dir, name)
					if !a.ignored[child] {
						r.children = append(r.children, child)
					}
				}
			}
			if hasBuild {
				r.build, err = a.readPackage(dir)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		var next []string
		for i, r := range results {
			next = append(next, r.children...)
			if r.build != nil && r.build.name != "" {
				pkg := dirs[i]
				if pkg == "." {
					pkg = ""
				}
				if a.files[pkg] == nil {
					a.files[pkg] = r.build
				}
				packages = append(packages, pkg)
			}
		}
		dirs = next
	}
	slices.Sort(packages)
	return packages, nil
}

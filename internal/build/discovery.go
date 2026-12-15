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

func (g *graph) ignoreDirectories(repo string, dirs stringList) {
	// Bazel wildcards are * and ?, with ** as a complete path segment.
	// Brackets are literal rather than path.Match character classes.
	for i, pattern := range dirs {
		pattern = strings.ReplaceAll(pattern, `\`, `\\`)
		dirs[i] = strings.ReplaceAll(pattern, `[`, `\[`)
	}
	if g.IgnoredDirs == nil {
		g.IgnoredDirs = make(map[string][]string)
	}
	g.IgnoredDirs[repo] = dirs
}

func (a *analyzer) ignoredDir(repo, rel string) bool {
	if repo == "" && a.ignored[rel] {
		return true
	}
	for _, pattern := range a.graph.IgnoredDirs[repo] {
		if match(pattern, rel, true) {
			return true
		}
	}
	return false
}

func (a *analyzer) ignoredPackage(pkg string) bool {
	repo, rel := splitRepository(pkg)
	if len(a.graph.IgnoredDirs[repo]) == 0 && (repo != "" || len(a.ignored) == 0) {
		return false
	}
	if rel == "" || rel == "." {
		return slices.Contains(a.graph.IgnoredDirs[repo], "**")
	}
	for rel != "" && rel != "." {
		if a.ignoredDir(repo, rel) {
			return true
		}
		rel = path.Dir(rel)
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
	if err := a.loadRepoDefaults(base); err != nil {
		return nil, err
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
					if !a.ignoredDir(splitRepository(child)) {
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

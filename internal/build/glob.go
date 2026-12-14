package build

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

type globRecord struct {
	Pkg              string
	Include, Exclude stringList
	Digest           string
	Directories      bool `json:",omitempty"`
	Subpackages      bool `json:",omitempty"`
}

// A recursive SDK glob can visit thousands of non-packages. Read their
// directories concurrently on a graph hit, using each listing for both
// package boundary checks and glob validation. The normal walk still
// discovers new directories and checks any newly added BUILD files.
func (a *analyzer) prefetchGlobDirs(g graph) {
	if len(g.Packages) < 64 || len(g.Globs) == 0 || a.opts.Jobs < 2 {
		return
	}
	recursive := make(map[string]bool)
	for _, pattern := range g.Globs {
		repo, _ := splitRepository(pattern.Pkg)
		if r := g.Repositories[repo]; r == nil || r.Archive == nil {
			continue
		}
		for _, include := range pattern.Include {
			if strings.Contains(include, "**") {
				recursive[pattern.Pkg] = true
				break
			}
		}
	}
	if len(recursive) == 0 {
		return
	}
	var dirs []string
	for pkg, digest := range g.Packages {
		if digest != "" || a.files[pkg] != nil || !strings.HasPrefix(pkg, "external/") {
			continue
		}
		for parent := path.Dir(pkg); parent != "."; parent = path.Dir(parent) {
			if recursive[parent] {
				dirs = append(dirs, pkg)
				break
			}
		}
	}
	if len(dirs) < 32 {
		return
	}
	listings := make([][]fs.DirEntry, len(dirs))
	parallelInputs(len(dirs), min(a.opts.Jobs, 8), func(i int) error {
		entries, err := os.ReadDir(g.Repositories.sourcePath(dirs[i]))
		if err == nil {
			listings[i] = entries
		}
		return nil
	})
	if a.listings == nil {
		a.listings = make(map[string][]fs.DirEntry, len(dirs))
	}
	for i, entries := range listings {
		if entries == nil {
			continue
		}
		a.listings[dirs[i]] = entries
		if !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == "BUILD" || e.Name() == "BUILD.bazel" }) {
			a.files[dirs[i]] = &packageFile{}
		}
	}
}

// Match ** as whole path segments, including zero directories.
func match(pattern, name string) bool {
	part, rest, more := strings.Cut(pattern, "/")
	first, tail, deep := strings.Cut(name, "/")
	if part == "**" {
		return !more || match(rest, name) || (deep && match(pattern, tail))
	}
	ok, _ := path.Match(part, first)
	return ok && more == deep && (!more || match(rest, tail))
}

// A prefix can only contribute files if at least one pattern has a
// remaining segment. Stop at ** because it can consume arbitrary depth.
func canDescend(pattern, dir string) bool {
	for {
		part, rest, more := strings.Cut(pattern, "/")
		if part == "**" {
			return true
		}
		first, tail, deep := strings.Cut(dir, "/")
		if ok, _ := path.Match(part, first); !more || !ok {
			return false
		}
		if !deep {
			return true
		}
		pattern, dir = rest, tail
	}
}

func (a *analyzer) glob(g globRecord) ([]string, error) {
	var found []string
	repo, _ := splitRepository(g.Pkg)
	source := a.graph.Repositories[repo]
	if err := source.ensureFiles(a.repositoryCache); err != nil {
		return nil, err
	}
	for _, patterns := range []stringList{g.Include, g.Exclude} {
		for _, pattern := range patterns {
			if !fs.ValidPath(pattern) {
				return nil, fmt.Errorf("invalid glob %q", pattern)
			}
			for _, segment := range strings.Split(pattern, "/") {
				if _, err := path.Match(segment, ""); err != nil || (strings.Contains(segment, "**") && segment != "**") {
					return nil, fmt.Errorf("invalid glob %q", pattern)
				}
			}
		}
	}
	var walk func(string) error
	walk = func(dir string) error {
		full := path.Join(g.Pkg, dir)
		entries, ok := a.listings[full]
		if !ok {
			var err error
			entries, err = os.ReadDir(a.graph.Repositories.sourcePath(full))
			if err != nil {
				return err
			}
			if a.listings == nil {
				a.listings = make(map[string][]fs.DirEntry)
			}
			a.listings[full] = entries
		}
		for _, entry := range entries {
			name := path.Join(dir, entry.Name())
			matches := func(p string) bool { return match(p, name) }
			directory := entry.IsDir()
			// Tar extraction checks directory aliases for cycles and escapes.
			if entry.Type()&fs.ModeSymlink != 0 && source != nil && source.Archive != nil {
				info, err := os.Stat(a.graph.Repositories.sourcePath(path.Join(full, entry.Name())))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return err
				}
				directory = info.IsDir()
			}
			if directory {
				descend := slices.ContainsFunc(g.Include, func(p string) bool { return canDescend(p, name) })
				if workspaceOutput(entry.Name()) || (!descend && (!(g.Directories || g.Subpackages) || !slices.ContainsFunc(g.Include, matches))) {
					continue
				}
				// Use the same package boundary check as label resolution.
				child := path.Join(g.Pkg, name)
				if a.ignored[child] {
					continue
				}
				f, err := a.lookup(child)
				if err != nil {
					return err
				}
				if f.name != "" {
					// subpackages returns only the nearest package on each
					// branch, even when the include pattern is recursive.
					if g.Subpackages && slices.ContainsFunc(g.Include, matches) && !slices.ContainsFunc(g.Exclude, matches) {
						found = append(found, name)
					}
					continue
				}
				if descend {
					if err := walk(name); err != nil {
						return err
					}
				}
				if !g.Directories {
					continue
				}
			}
			if !g.Subpackages && slices.ContainsFunc(g.Include, matches) && !slices.ContainsFunc(g.Exclude, matches) {
				found = append(found, name)
			}
		}
		return nil
	}
	err := walk(".")
	slices.Sort(found)
	return found, err
}

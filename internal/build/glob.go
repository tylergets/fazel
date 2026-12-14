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

func (g globRecord) files() ([]string, error) {
	var found []string
	dir := g.Pkg
	if dir == "" {
		dir = "."
	}
	root := os.DirFS(dir)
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
	err := fs.WalkDir(root, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if d.IsDir() {
			if workspaceOutput(d.Name()) {
				return fs.SkipDir
			}
			// Do not descend into a nested package, even for **.
			for _, base := range []string{"BUILD.bazel", "BUILD"} {
				if _, err := fs.Stat(root, path.Join(name, base)); err == nil {
					return fs.SkipDir
				} else if !os.IsNotExist(err) {
					return err
				}
			}
			for _, pattern := range g.Include {
				if strings.Contains(pattern, "**") || strings.Count(pattern, "/") > strings.Count(name, "/") {
					return nil
				}
			}
			return fs.SkipDir
		}
		for _, pattern := range g.Exclude {
			if match(pattern, name) {
				return nil
			}
		}
		for _, pattern := range g.Include {
			if match(pattern, name) {
				found = append(found, name)
				break
			}
		}
		return nil
	})
	slices.Sort(found)
	return found, err
}

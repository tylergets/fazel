package build

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"fazel/internal/cache"
)

type moduleID struct{ name, version string }

type module struct {
	name, version string
	level         int
	deps          []moduleID
	nodeps        []moduleID
	imports       map[string]repoImport
	uses          []*extension
}

func registryFile(name string) ([]byte, error) {
	if filename, ok := strings.CutPrefix(name, "file://"); ok {
		return os.ReadFile(filename)
	}
	root := strings.TrimPrefix(os.Getenv("BAZEL_REGISTRY"), "file://")
	if root == "" {
		return nil, fmt.Errorf("set BAZEL_REGISTRY to a local Bazel registry to load %s", name)
	}
	return os.ReadFile(path.Join(root, "modules", name))
}

func (r *resolver) metadata(filename string) ([]byte, error) {
	module, _, _ := strings.Cut(filename, "/")
	if root := r.single[module].registry; root != "" {
		filename = "file://" + path.Join(root, "modules", filename)
	}
	data, err := registryFile(filename)
	if err != nil {
		return nil, err
	}
	if r.a.graph.Registry == nil {
		r.a.graph.Registry = map[string]string{}
	}
	r.a.graph.Registry[filename] = cache.Digest(data)
	return data, nil
}

// Discover all requested versions, including dependencies of versions that
// may lose selection. Only a label lookup materializes a selected archive.
func (r *resolver) discover(root *module) error {
	var queue []moduleID
	seen := map[moduleID]bool{}
	winners := map[string]*module{}
	// A nodep edge contributes to version selection only after a regular
	// edge reaches the same module. It never grants an import or brings
	// otherwise unreachable modules into the extension traversal.
	waiting := map[string][]moduleID{}
	enqueue := func(m *module) {
		queue = append(queue, m.deps...)
		for _, dep := range m.nodeps {
			if winners[dep.name+"~"] != nil {
				queue = append(queue, dep)
			} else {
				waiting[dep.name] = append(waiting[dep.name], dep)
			}
		}
	}
	enqueue(root)
	tools := false
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		key := id.name + "~"
		if id.name == root.name {
			continue
		}
		dir := r.overrides[key]
		if dir != "" {
			id.version = ""
		} else if pin := r.single[id.name].version; pin != "" {
			// Rewrite every edge before looking up metadata. The requested
			// version can be missing or have a different compatibility level.
			id.version = pin
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		var filename string
		var data []byte
		var err error
		if dir != "" {
			r.a.graph.Repositories[key] = &repository{Root: dir}
			filename = path.Join("external", key, "MODULE.bazel")
			data, err = r.a.graph.Repositories.readFile(filename)
			r.a.graph.Modules[filename] = cache.Digest(data)
		} else {
			if id.version == "" {
				return fmt.Errorf("@%s requires a version or local_path_override", id.name)
			}
			if !tools && os.Getenv("FAZEL_BAZEL_TOOLS") != "" {
				// Bazel's built-in module participates in minimum version selection.
				tools = true
				r.a.graph.Repositories["bazel_tools"] = &repository{}
				const builtin = "external/bazel_tools/MODULE.bazel"
				src, err := r.a.graph.Repositories.readFile(builtin)
				if err != nil {
					return err
				}
				r.a.graph.Modules[builtin] = cache.Digest(src)
				m := new(module)
				if err := r.declarations(m, "bazel_tools", builtin, src); err != nil {
					return err
				}
				enqueue(m)
			}
			filename = path.Join(id.name, id.version, "MODULE.bazel")
			data, err = r.metadata(filename)
			if patches := r.single[id.name].patches; err == nil && patches != nil {
				data, err = patches.patchModule(data)
			}
		}
		if err != nil {
			return err
		}
		m := new(module)
		if err := r.declarations(m, key, filename, data); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		if m.name != id.name || dir == "" && m.version != id.version {
			return fmt.Errorf("%s declares unexpected module %s@%s", filename, m.name, m.version)
		}
		prev := winners[key]
		if prev != nil && prev.level != m.level {
			return fmt.Errorf("%s: incompatible module levels %d and %d", id.name, prev.level, m.level)
		}
		if prev == nil || compareVersion(m.version, prev.version) > 0 {
			winners[key] = m
		}
		enqueue(m)
		if pending := waiting[id.name]; pending != nil {
			queue = append(queue, pending...)
			delete(waiting, id.name)
		}
	}
	for name := range r.single {
		if winners[name+"~"] == nil {
			return fmt.Errorf("override for nonexistent module %q", name)
		}
	}
	r.versions = make(map[string]string, len(winners))
	for key, m := range winners {
		r.imports[key] = m.imports
		r.versions[key] = m.version
		for alias, imp := range m.imports {
			if imp.name == root.name+"~" && imp.ext == nil {
				m.imports[alias] = repoImport{}
			}
		}
	}
	// Extension tags follow breadth-first module order, excluding versions
	// and entire subtrees that disappeared during version selection.
	r.modules = []*module{root}
	visited := map[string]bool{root.name: true}
	for i := 0; i < len(r.modules); i++ {
		for _, dep := range r.modules[i].deps {
			if !visited[dep.name] {
				visited[dep.name] = true
				r.modules = append(r.modules, winners[dep.name+"~"])
			}
		}
	}
	return nil
}

// Bazel's relaxed versions have arbitrary-length release tuples. Numeric
// identifiers sort before words, and a final release follows prereleases.
func compareVersion(a, b string) int {
	a, _, _ = strings.Cut(a, "+")
	b, _, _ = strings.Cut(b, "+")
	ar, ap, _ := strings.Cut(a, "-")
	br, bp, _ := strings.Cut(b, "-")
	if n := compareIdentifiers(ar, br); n != 0 {
		return n
	}
	if ap == "" || bp == "" {
		return cmp.Compare(len(bp), len(ap))
	}
	return compareIdentifiers(ap, bp)
}

func compareIdentifiers(a, b string) int {
	return slices.CompareFunc(strings.Split(a, "."), strings.Split(b, "."), func(x, y string) int {
		xNum := strings.Trim(x, "0123456789") == ""
		yNum := strings.Trim(y, "0123456789") == ""
		if xNum && !yNum {
			return -1
		}
		if !xNum && yNum {
			return 1
		}
		if xNum {
			x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
			if n := cmp.Compare(len(x), len(y)); n != 0 {
				return n
			}
		}
		return strings.Compare(x, y)
	})
}

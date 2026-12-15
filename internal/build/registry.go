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
type moduleDep struct {
	moduleID
	maxLevel int
}

type module struct {
	name, version string
	level         int
	deps          []moduleDep
	nodeps        []moduleID
	imports       map[string]repoImport
	uses          []*extension
	toolchains    []string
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

func (r *resolver) registryPath(filename string) string {
	module, _, _ := strings.Cut(filename, "/")
	if root := r.pins[module].registry; root != "" {
		return "file://" + path.Join(root, "modules", filename)
	}
	return filename
}

func (r *resolver) metadata(filename string) ([]byte, error) {
	filename = r.registryPath(filename)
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
// may lose selection. Registry archives stay lazy. An archive override
// supplies its own MODULE.bazel and must be verified before discovery.
func (r *resolver) discover(root *module) error {
	if r.a.progress != nil {
		defer r.a.progress.Activity("Resolving module versions")()
	}
	var queue []moduleID
	seen := map[moduleID]*module{}
	winners := map[string]*module{}
	var choices map[string][]*module
	// A nodep edge contributes to version selection only after a regular
	// edge reaches the same module. It never grants an import or brings
	// otherwise unreachable modules into the extension traversal.
	waiting := map[string][]moduleID{}
	enqueue := func(m *module) {
		for _, dep := range m.deps {
			queue = append(queue, dep.moduleID)
		}
		for _, dep := range m.nodeps {
			if winners[dep.name] != nil {
				queue = append(queue, dep)
			} else {
				waiting[dep.name] = append(waiting[dep.name], dep)
			}
		}
	}
	enqueue(root)
	var tools *module
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		key := id.name
		if id.name == root.name {
			continue
		}
		repo := r.moduleRepo(key)
		dir := r.overrides[repo]
		pin := r.pins[key]
		nonRegistry := dir != "" || pin.archive != nil
		if nonRegistry {
			id.version = ""
		} else if pin.version != "" {
			// Rewrite every edge before looking up metadata. The requested
			// version can be missing or have a different compatibility level.
			id.version = pin.version
		}
		if seen[id] != nil {
			continue
		}
		var filename string
		var data []byte
		var err error
		if nonRegistry {
			src := &repository{Root: dir, Archive: pin.archive}
			if src.Archive != nil {
				if err := src.materializeArchive(r.a.repositoryCache); err != nil {
					return fmt.Errorf("archive_override for %s: %w", key, err)
				}
			}
			r.a.graph.Repositories[repo] = src
			filename = path.Join("external", repo, "MODULE.bazel")
			data, err = r.a.graph.Repositories.readFile(filename)
			r.a.graph.Modules[filename] = cache.Digest(data)
		} else {
			if id.version == "" {
				return fmt.Errorf("@%s requires a version or local_path_override", id.name)
			}
			if tools == nil && bazelToolsRoot() != "" {
				// Bazel's built-in module participates in minimum version selection.
				r.a.graph.Repositories["bazel_tools"] = &repository{}
				const builtin = "external/bazel_tools/MODULE.bazel"
				src, err := r.a.graph.Repositories.readFile(builtin)
				if err != nil {
					return err
				}
				r.a.graph.Modules[builtin] = cache.Digest(src)
				tools = new(module)
				if err := r.declarations(tools, "bazel_tools", builtin, src); err != nil {
					return err
				}
				r.scopes["bazel_tools"] = &repoScope{tools.imports}
				enqueue(tools)
			}
			filename = path.Join(id.name, id.version, "MODULE.bazel")
			data, err = r.metadata(filename)
			if err == nil && pin.patches != nil {
				data, err = pin.patches.patchModule(data)
			}
		}
		if err != nil {
			return err
		}
		m := new(module)
		if err := r.declarations(m, repo, filename, data); err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		if m.name != id.name || !nonRegistry && m.version != id.version {
			return fmt.Errorf("%s declares unexpected module %s@%s", filename, m.name, m.version)
		}
		seen[id] = m
		prev := winners[key]
		if prev == nil {
			winners[key] = m
		} else if prev.level == m.level && choices[key] == nil {
			if compareVersion(m.version, prev.version) > 0 {
				winners[key] = m
			}
		} else {
			// Most graphs have only one compatibility level per name.
			// Keep the highest requested version at each additional level.
			if choices == nil {
				choices = make(map[string][]*module)
			}
			options := choices[key]
			if options == nil {
				options = []*module{prev}
			}
			j, found := slices.BinarySearchFunc(options, m.level, func(option *module, level int) int {
				return cmp.Compare(option.level, level)
			})
			if !found {
				choices[key] = slices.Insert(options, j, m)
			} else if compareVersion(m.version, options[j].version) > 0 {
				options[j] = m
			}
		}
		enqueue(m)
		if pending := waiting[id.name]; pending != nil {
			queue = append(queue, pending...)
			delete(waiting, id.name)
		}
	}
	if len(choices) > 0 {
		if err := selectLevels(root, tools, seen, choices, winners); err != nil {
			return err
		}
	}
	for name := range r.pins {
		if winners[name] == nil {
			return fmt.Errorf("override for nonexistent module %q", name)
		}
	}
	r.versions = make(map[string]string, len(winners))
	rootRepo := r.moduleRepo(root.name)
	for name, m := range winners {
		key := r.moduleRepo(name)
		r.scopes[key] = &repoScope{m.imports}
		r.versions[key] = m.version
		for alias, imp := range m.imports {
			if imp.name == rootRepo && imp.ext == nil {
				m.imports[alias] = repoImport{}
			}
		}
	}
	// Extension tags and toolchain registrations follow breadth-first order,
	// excluding subtrees that disappeared during version selection.
	r.modules = []*module{root}
	visited := map[string]bool{root.name: true}
	for i := 0; i < len(r.modules); i++ {
		for _, dep := range r.modules[i].deps {
			if !visited[dep.name] {
				visited[dep.name] = true
				r.modules = append(r.modules, winners[dep.name])
			}
		}
	}
	return nil
}

// Resolve only edges reachable after version selection. A discarded version
// may have pulled in a conflicting level. As in Bazel, try the lowest allowed
// level first and retry a choice if another reachable dependency rejects it.
func selectLevels(root, tools *module, seen map[moduleID]*module, choices map[string][]*module, winners map[string]*module) error {
	queue := []*module{root}
	if tools != nil {
		queue = append(queue, tools)
	}
	visited := map[string]bool{root.name: true}
	for i := 0; i < len(queue); i++ {
		for _, dep := range queue[i].deps {
			if dep.name == root.name {
				continue
			}
			key := dep.name
			selected := winners[key]
			if options, mixed := choices[key]; mixed {
				minLevel, maxLevel := seen[dep.moduleID].level, dep.maxLevel
				if maxLevel < 0 {
					maxLevel = minLevel
				}
				conflict := fmt.Errorf("%s requires %s compatibility level %d..%d", queue[i].name, dep.name, minLevel, maxLevel)
				if options != nil {
					choices[key] = nil
					for _, candidate := range options {
						if candidate.level < minLevel || candidate.level > maxLevel {
							continue
						}
						winners[key] = candidate
						conflict = selectLevels(root, tools, seen, choices, winners)
						if conflict == nil {
							return nil
						}
					}
					choices[key] = options
					winners[key] = selected
					return conflict
				}
				if selected.level < minLevel || selected.level > maxLevel {
					return conflict
				}
			}
			if !visited[dep.name] {
				visited[dep.name] = true
				queue = append(queue, selected)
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

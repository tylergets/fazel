package build

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"

	"fazel/internal/cache"
	starlarkjson "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Execution paths always use Bazel's canonical name. Only filesystem reads
// translate them to a checkout, a pinned tool directory or an offline distdir.
type repositories map[string]*repository

type repository struct {
	Root             string                  `json:",omitempty"`
	Archive          *archiveSource          `json:",omitempty"`
	TarZstd          string                  `json:",omitempty"` // optional transport, not part of the recipe
	Deferred         map[string]archiveInput `json:",omitempty"` // repository-relative paths
	unpack           func() error
	Generated        map[string]repoFile `json:",omitempty"`
	PinnedTree       string              `json:",omitempty"` // original generated tree key before pruning
	download         func(*downloadedFile) (string, error)
	localRoot        string            // local to this cache, never serialized
	Build            map[string]string `json:",omitempty"`
	Download, SHA256 string            `json:",omitempty"`
}

// A fresh worker can compute action keys for a pinned archive member
// without extracting it. A miss still stages the verified bytes.
type archiveInput struct {
	Digest string
	Mode   os.FileMode
}

func splitRepository(name string) (string, string) {
	if rest, ok := strings.CutPrefix(name, "external/"); ok {
		repo, rel, _ := strings.Cut(rest, "/")
		return repo, rel
	}
	return "", name
}

// File.short_path uses the sibling repository, unlike Bazel 7's legacy rootpath.
func shortPath(rel string) string {
	if rest, ok := strings.CutPrefix(rel, "external/"); ok {
		return "../" + rest
	}
	return rel
}

func bazelToolsRoot() string {
	if strings.HasPrefix(os.Getenv("USE_BAZEL_VERSION"), "9.") {
		if root := os.Getenv("FAZEL_BAZEL_TOOLS_9"); root != "" {
			return root
		}
	}
	return os.Getenv("FAZEL_BAZEL_TOOLS")
}

func (repos repositories) sourcePath(name string) string {
	if len(repos) == 0 {
		return name
	}
	repo, rel := splitRepository(name)
	r := repos[repo]
	if r == nil {
		return name
	}
	if repo == "bazel_tools" {
		return path.Join(bazelToolsRoot(), rel)
	}
	if r.Archive != nil || r.Generated != nil {
		if r.localRoot == "" {
			return ""
		}
		return path.Join(r.localRoot, rel)
	}
	if r.Download != "" && rel == "file/downloaded" {
		if dist := os.Getenv("BAZEL_DISTDIR"); dist != "" {
			return path.Join(dist, r.Download)
		}
	}
	if r.Build != nil {
		// Never fall back to a similarly named main-repository source.
		return ""
	}
	return path.Join(r.Root, rel)
}

// Concurrent worktrees may finish the same repository independently.
// A complete directory from another writer is equally valid.
func (r *repository) publish(temp string) error {
	if err := os.Rename(temp, r.localRoot); err != nil {
		if info, statErr := os.Stat(r.localRoot); statErr != nil || !info.IsDir() {
			return err
		}
	}
	return nil
}

// A restored graph already describes all repositories. On a fresh worker
// their verified trees can be reconstructed independently. Reserve a second
// job per archive worker for pipelined gzip decompression.
func (repos repositories) restore(c repositoryCache) error {
	type extraction struct {
		repo *repository
		size int64
	}
	var pending []extraction
	for _, repo := range repos {
		if src := repo.Archive; src != nil {
			if repo.archiveReady(c.store.Dir) {
				// The pin, not the worker's extracted copy, determines the
				// action key. Keep deferred digests here too: stageSource
				// verifies the actual bytes on the first action miss.
				continue
			}
			if repo.Deferred != nil {
				// archiveReady has fixed localRoot. Parallel consumers may
				// need the same tool, including in separate execution trees.
				repo.unpack = sync.OnceValue(func() error { return repo.extractArchive(c) })
				continue
			}
			// Start the largest archives first so other workers can finish
			// the smaller ones while a large dependency is unpacking.
			var size int64
			for _, part := range append([]*archiveSource{src}, src.Additional...) {
				if part == nil {
					return fmt.Errorf("invalid additional archive")
				}
				filename, err := distPath(part.File)
				if err == nil {
					if info, err := os.Stat(filename); err == nil {
						size += info.Size()
						continue
					}
				}
				// A missing distfile may be fetched by the extraction worker.
				// Keep network I/O out of the serial scheduling pass.
				size += 1 << 20
			}
			pending = append(pending, extraction{repo, size})
		} else if key := repo.PinnedTree; key != "" {
			// A package tree cache hit doesn't need the original npm tarball.
			// Keep the full tree's location for workers that already have it.
			if len(key) != 64 || !validPath(key) || path.Base(key) != key {
				return fmt.Errorf("invalid generated repository key")
			}
			repo.localRoot = path.Join(c.store.Dir, "repositories", key)
			repo.download = c.downloadPath
		} else if repo.Generated != nil {
			pending = append(pending, extraction{repo, 0})
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if c.progress != nil {
		defer c.progress.Activity(fmt.Sprintf("Restoring %d repositories", len(pending)))()
	}
	slices.SortFunc(pending, func(x, y extraction) int { return cmp.Compare(y.size, x.size) })
	workers := max(1, min(c.jobs/2, 4, len(pending)))
	c.jobs /= workers
	return parallelInputs(len(pending), workers, func(i int) error {
		repo := pending[i].repo
		if repo.Generated != nil {
			return repo.materializeGenerated(c)
		}
		return repo.extractArchive(c)
	})
}

func (repos repositories) readFile(name string) ([]byte, error) {
	if len(repos) == 0 {
		return os.ReadFile(name)
	}
	repo, rel := splitRepository(name)
	r := repos[repo]
	if r != nil && r.Generated != nil && r.localRoot == "" {
		if file, ok := r.Generated[rel]; ok {
			return file.Data, nil
		}
		return nil, os.ErrNotExist
	}
	if r != nil && r.Build != nil {
		if content, ok := r.Build[rel]; ok {
			return []byte(content), nil
		}
		return nil, os.ErrNotExist
	}
	return os.ReadFile(repos.sourcePath(name))
}

func (r *repository) ensureFiles(c repositoryCache) error {
	if r != nil && r.Generated != nil && r.localRoot == "" {
		return r.materializeGenerated(c)
	}
	return nil
}

// A pinned archive used only for analysis is represented by its inputs:
// the loader records source.json, patches, overlays and the declarations
// that supplied the pin. A fresh worker needn't download and unpack the
// same tree just to rediscover the same BUILD files and .bzl code.
func (g *graph) finishRepositories(c repositoryCache, requested []string) error {
	if len(g.Repositories) == 0 {
		return nil
	}
	ephemeral := make(map[string]bool)
	for name, r := range g.Repositories {
		// Generated repositories are captured outputs of analysis, not
		// independent inputs. A worker restoring the graph doesn't need
		// Gazelle's bootstrap binaries or the original worker's go.env.
		// Retain physical consumers and unpinned tools below.
		if r.Archive.pinned() || r.Generated != nil {
			ephemeral[name] = true
		}
	}
	// Large SDKs use a packed table of 36 bytes per member before base64.
	const maxDeferredMembers = 16384
	candidates := make(map[string][]string)
	for _, name := range g.Sources {
		repo, _ := splitRepository(name)
		r := g.Repositories[repo]
		if r != nil {
			if members, seen := candidates[repo]; seen {
				if len(members) == maxDeferredMembers {
					candidates[repo] = nil
				} else if members != nil {
					candidates[repo] = append(members, name)
				}
			} else if ephemeral[repo] {
				candidates[repo] = []string{name}
			}
			delete(ephemeral, repo)
		}
		if err := r.ensureFiles(c); err != nil {
			return err
		}
	}
	maps.DeleteFunc(candidates, func(_ string, members []string) bool { return members == nil })
	// A directory symlink has no source-file input of its own, but its
	// repository still has to be reconstructed on another worker.
	for _, repo := range g.RepoLinks {
		delete(ephemeral, repo)
		delete(candidates, repo)
		if err := g.Repositories[repo].ensureFiles(c); err != nil {
			return err
		}
	}
	// Unpinned tools still need a physical digest and mode check. Only
	// defer tools that will have a recorded digest in the action inputs.
	for name := range g.RepoTools {
		repo, rel := splitRepository(name)
		r := g.Repositories[repo]
		if r == nil || r.Archive == nil && r.Generated[rel].Download == nil {
			delete(ephemeral, repo)
			delete(candidates, repo)
		} else if !slices.Contains(candidates[repo], name) {
			delete(candidates, repo)
		}
	}
	for name, r := range g.Repositories {
		if src := r.Archive; !ephemeral[name] && src != nil && (src.isXZ() || src.gzipTool()) {
			r.TarZstd = src.snapshotDigest(c)
		}
	}
	for name := range ephemeral {
		delete(g.Repositories, name)
	}
	maps.DeleteFunc(g.RepoTools, func(name, _ string) bool {
		repo, _ := splitRepository(name)
		return ephemeral[repo]
	})
	if len(candidates) != 0 {
		if err := g.recordDeferredInputs(c, candidates, requested); err != nil {
			return err
		}
		for repo := range candidates {
			if r := g.Repositories[repo]; r.Deferred != nil || r.PinnedTree != "" {
				ephemeral[repo] = true
			}
		}
	}
	for _, r := range g.Repositories {
		if err := r.retainGeneratedPayloads(); err != nil {
			return err
		}
	}
	if len(ephemeral) > 0 {
		unused := func(name string) bool {
			repo, _ := splitRepository(name)
			return ephemeral[repo]
		}
		maps.DeleteFunc(g.Modules, func(name, _ string) bool { return unused(name) })
		maps.DeleteFunc(g.Packages, func(pkg, _ string) bool { return unused(pkg) })
		maps.DeleteFunc(g.MissingFiles, func(name string, _ bool) bool { return unused(name) })
		maps.DeleteFunc(g.ToolchainPackages, func(pkg string, _ []string) bool { return unused(pkg) })
		g.Globs = slices.DeleteFunc(g.Globs, func(pattern globRecord) bool { return unused(pattern.Pkg) })
	}
	return nil
}

// Even a tiny source can be the only input from a large archive, e.g.
// Protobuf's file_concat/main.cc. Published links, top-level files and
// runfiles can require a physical path even on a hit.
func (g *graph) recordDeferredInputs(c repositoryCache, candidates map[string][]string, requested []string) error {
	keep := func(files []string) {
		for _, file := range files {
			repo, _ := splitRepository(file)
			delete(candidates, repo)
		}
	}
	keep(requested)
	keep(g.Programs)
	for _, files := range g.Runfiles {
		keep(files.inputs())
	}
	for i := range g.Actions {
		if act := &g.Actions[i]; act.Link != 0 || act.NoSandbox || act.Text != nil && act.Text.Manifest != nil {
			keep(act.Inputs)
		}
	}
	var names []string
	for repo, members := range candidates {
		r := g.Repositories[repo]
		if r.Generated == nil {
			names = append(names, members...)
			continue
		}
		r.deferGenerated(members)
	}
	// rules_ts supplies one directory per native platform. Hash them in the
	// same bounded pool as independent files, then publish complete maps.
	inputs := make([]archiveInput, len(names))
	err := parallelInputs(len(names), min(c.jobs, 8), func(i int) error {
		filename := g.Repositories.sourcePath(names[i])
		info, err := os.Stat(filename)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			inputs[i].Mode = os.ModeDir | 0555
			inputs[i].Digest, err = repositoryDirectory(filename, "", c.store.Dir)
		case info.Mode().IsRegular():
			inputs[i].Mode = 0444 | info.Mode()&0111
			inputs[i].Digest, err = fileDigest(filename, info, c.store.Dir)
		default:
			return fmt.Errorf("%s is not a regular file or directory", filename)
		}
		return err
	})
	if err != nil {
		return err
	}
	for i, name := range names {
		repo, rel := splitRepository(name)
		r := g.Repositories[repo]
		if r.Deferred == nil {
			r.Deferred = make(map[string]archiveInput, len(candidates[repo]))
		}
		r.Deferred[rel] = inputs[i]
	}
	return nil
}

// Gazelle captures whole modules, including tests, examples and unrelated
// packages. Keep just the files staged by actions. For a directory input
// (e.g. a patched npm package) retain its complete subtree instead.
func (r *repository) deferGenerated(members []string) {
	tree := make(map[string]repoFile, len(members))
	for _, member := range members {
		_, rel := splitRepository(member)
		if file, ok := r.Generated[rel]; ok {
			if file.Metadata != nil || file.Link != "" || file.Directory {
				return
			}
			tree[rel] = file
			continue
		}
		if len(members) != 1 {
			return
		}
		for name, file := range r.Generated {
			if strings.HasPrefix(name, rel+"/") {
				if file.Download != nil || file.Metadata != nil || file.Link != "" {
					return
				}
				tree[name] = file
			}
		}
	}
	if len(tree) == 0 {
		return
	}
	r.Generated = tree
	r.PinnedTree = path.Base(r.localRoot)
}

func validRepo(name string) bool {
	return validPath(name) && !strings.ContainsAny(name, "/~@")
}

func (g *graph) workspace() (string, error) {
	if g.Workspace == "" {
		ws, err := workspaceName()
		if err != nil {
			return "", err
		}
		g.Workspace = ws
	}
	return g.Workspace, nil
}

func (a *analyzer) parseLabel(pkg, text string) (label, error) {
	return a.parseLabelMode(pkg, text, false)
}

// Repository attribute labels need canonical names, but unused default
// tools (for example pnpm when lockfile updates are off) need no sources.
func (a *analyzer) parseLabelMode(pkg, text string, lazy bool) (label, error) {
	if raw, canonical := strings.CutPrefix(text, "@@"); canonical {
		name, rest, ok := strings.Cut(raw, "//")
		if !ok || name != "" && (!validPath(name) || strings.ContainsAny(name, "/@")) {
			return label{}, fmt.Errorf("invalid canonical label %q", text)
		}
		l, err := parseLabel("", "//"+rest)
		if err != nil || name == "" {
			return l, err
		}
		if !lazy {
			r, err := a.resolver()
			if err != nil {
				return label{}, err
			}
			if _, err := r.materialize(name, name); err != nil {
				return label{}, err
			}
		}
		l.pkg = path.Join("external", name, l.pkg)
		return l, nil
	}
	if !strings.HasPrefix(text, "@") && !strings.HasPrefix(text, "//") {
		return parseLabel(pkg, text)
	}
	repo, _ := splitRepository(pkg)
	if text == "//visibility" || text == "//conditions" || strings.HasPrefix(text, "//visibility:") || strings.HasPrefix(text, "//conditions:") {
		repo = ""
	}
	if raw, ok := strings.CutPrefix(text, "@"); ok {
		name, rest, ok := strings.Cut(raw, "//")
		if !ok && name != "" {
			// @foo is shorthand for @foo//:foo, using the apparent name.
			rest, ok = ":"+name, true
		}
		if !ok || name != "" && !validRepo(name) {
			return label{}, fmt.Errorf("invalid repository label %q", text)
		}
		text = "//" + rest
		ws, err := a.graph.workspace()
		if err != nil {
			return label{}, err
		}
		if name == "" || name == ws {
			repo = ""
		} else {
			r, err := a.resolver()
			if err != nil {
				return label{}, err
			}
			repo, err = r.resolveName(repo, name, lazy)
			if err != nil {
				return label{}, err
			}
		}
	}
	l, err := parseLabel("", text)
	if err == nil && repo != "" {
		l.pkg = path.Join("external", repo, l.pkg)
	}
	return l, err
}

// Defer extension execution until an imported repository is referenced.
// use_extension and use_repo may precede bazel_dep and local_path_override.
type extension struct {
	*starlarkstruct.Struct
	from, file, symbol string
	resolving          bool
	loading            *label
	dev                bool
	ignored            bool
	tags               []extensionTag
	overrides          map[string]repoRedirect
	direct             []starlark.Tuple // use_repo_rule invocation, evaluated on first reference
}

type repoRedirect struct {
	alias  string
	inject bool // inject_repo adds a name; override_repo replaces a generated one.
}

type extensionTag struct {
	name   string
	args   starlark.Tuple
	kwargs []starlark.Tuple
}

// Keep unused extensions lazy. Their tag schemas are only available after
// version selection and loading the defining .bzl file.
func (e *extension) Attr(name string) (starlark.Value, error) {
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if !e.ignored {
			e.tags = append(e.tags, extensionTag{name, args, kwargs})
		}
		return starlark.None, nil
	}), nil
}

type repoImport struct {
	name      string
	ext       *extension
	rootAlias string // override_repo resolves through the root's mapping
}

// Repositories generated by one extension share a single alias table.
// Keep its identity so manifests can filter it once for all siblings.
type repoScope struct {
	entries map[string]repoImport
}

func (r *resolver) imports(repo string) map[string]repoImport {
	if scope := r.scopes[repo]; scope != nil {
		return scope.entries
	}
	return nil
}

type resolver struct {
	a          *analyzer
	modules    []*module
	pending    map[string]func() error
	deferred   map[string]repoImport // canonical labels whose extensions haven't run
	scopes     map[string]*repoScope
	overrides  map[string]string
	pins       map[string]modulePin
	extensions map[string]bool
	redirects  map[string]map[string]repoRedirect // extension prefix -> sibling name -> root import
	facts      *lockFacts
	lockDigest string
	versions   map[string]string
	archives   map[string]*archiveSource
	goCaches   map[string]string // generated repository root -> writable cache for this analysis
	separator  string
}

// Bazel 9 uses '+' for module and extension repositories. The platforms
// module keeps its unversioned name so it can be referenced by builtins.
func (r *resolver) moduleRepo(name string) string {
	if name == "platforms" {
		return name
	}
	return name + r.separator
}

func (a *analyzer) resolver() (*resolver, error) {
	if a.repos != nil {
		return a.repos, nil
	}
	r := &resolver{a: a, scopes: map[string]*repoScope{}, overrides: map[string]string{}, extensions: map[string]bool{}}
	r.separator = "~"
	if strings.HasPrefix(a.bazelVersion, "9.") {
		r.separator = "+"
	}
	a.repos = r
	a.graph.Repositories = repositories{}
	for _, filename := range []string{"MODULE.bazel", "WORKSPACE.bazel", "WORKSPACE"} {
		data, err := os.ReadFile(filename)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		a.graph.Modules[filename] = cache.Digest(data)
		m := new(module)
		if err := r.declarations(m, "", filename, data); err != nil {
			return nil, err
		}
		// Bazel 7.6's cc_configure.WORKSPACE supplies the default rules_cc
		// from workspace_deps.bzl unless the workspace provides its own.
		if _, declared := m.imports["rules_cc"]; !declared && filename != "MODULE.bazel" {
			if r.archives == nil {
				r.archives = make(map[string]*archiveSource)
			}
			r.archives["rules_cc"] = &archiveSource{
				File: "rules_cc-0.0.9.tar.gz", Prefix: "rules_cc-0.0.9",
				SHA256: "2037875b9a4456dce4a79d112a8ae885bbc4aad968e6587dca6e64f3a0900cdf",
			}
			m.imports["rules_cc"] = repoImport{name: "rules_cc"}
		}
		return r, r.discover(m)
	}
	return nil, fmt.Errorf("missing MODULE.bazel or WORKSPACE")
}

func (r *resolver) declarations(m *module, repo, filename string, data []byte) error {
	imports := map[string]repoImport{}
	m.imports = imports
	if repo == "" {
		r.scopes[""] = &repoScope{imports}
	}
	add := func(alias string, imp repoImport) error {
		if imp.ext != nil && imp.ext.overrides[imp.name].inject {
			return fmt.Errorf("cannot import injected repository @%s with use_repo", imp.name)
		}
		_, exists := imports[alias]
		if !validRepo(alias) || !validRepo(strings.TrimSuffix(imp.name, r.separator)) || exists {
			return fmt.Errorf("invalid or duplicate repository @%s", alias)
		}
		imports[alias] = imp
		return nil
	}
	call := func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		unpack := func(params ...any) error { return starlark.UnpackArgs(fn.Name(), args, kwargs, params...) }
		var name, version, alias, dir string
		var dev bool
		switch fn.Name() {
		case "module", "workspace":
			var constraints stringList
			if err := unpack("name", &name, "version?", &version, "repo_name?", &alias, "compatibility_level?", &m.level, "bazel_compatibility?", &constraints); err != nil {
				return nil, err
			}
			m.name, m.version = name, version
			if repo != "" && strings.TrimSuffix(repo, r.separator) != name {
				return nil, fmt.Errorf("%s declares unexpected module %q", filename, name)
			}
			if alias == "" {
				alias = name
			}
			imports[alias] = repoImport{name: repo}
		case "bazel_dep":
			var repoName starlark.Value = starlark.String("")
			maxLevel := -1
			if err := unpack("name", &name, "version?", &version, "repo_name?", &repoName, "dev_dependency?", &dev, "max_compatibility_level?", &maxLevel); err != nil {
				return nil, err
			}
			if dev && repo != "" {
				return starlark.None, nil
			}
			if !validRepo(name) || version != "" && !validRepo(version) {
				return nil, fmt.Errorf("invalid module %q version %q", name, version)
			}
			if repoName == starlark.None {
				m.nodeps = append(m.nodeps, moduleID{name, version})
				return starlark.None, nil
			}
			alias, ok := starlark.AsString(repoName)
			if !ok {
				return nil, fmt.Errorf("bazel_dep: expected a string or None for repo_name, got %s", repoName.Type())
			}
			m.deps = append(m.deps, moduleDep{moduleID{name, version}, maxLevel})
			if alias == "" {
				alias = name
			}
			return starlark.None, add(alias, repoImport{name: r.moduleRepo(name)})
		case "local_path_override", "local_repository":
			key := "module_name"
			if fn.Name() == "local_repository" {
				key = "name"
			}
			if err := unpack(key, &name, "path", &dir); err != nil {
				return nil, err
			}
			if dir == "" || !validRepo(name) {
				return nil, fmt.Errorf("invalid local repository @%s", name)
			}
			if key == "name" {
				if err := add(name, repoImport{name: name}); err != nil {
					return nil, err
				}
			} else {
				if _, exists := r.pins[name]; exists || r.overrides[r.moduleRepo(name)] != "" {
					return nil, fmt.Errorf("multiple overrides for module %q", name)
				}
				name = r.moduleRepo(name)
			}
			r.overrides[name] = dir
		case "use_repo_rule":
			var file, symbol string
			if err := unpack("repo_rule_bzl_file", &file, "repo_rule_name", &symbol); err != nil {
				return nil, err
			}
			return starlark.NewBuiltin(symbol, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
				if len(args) != 0 {
					return nil, fmt.Errorf("%s requires named arguments", symbol)
				}
				ext := &extension{from: repo, file: file, symbol: symbol}
				var name string
				for _, pair := range kwargs {
					switch pair[0] {
					case starlark.String("name"):
						name, _ = starlark.AsString(pair[1])
					case starlark.String("dev_dependency"):
						if pair[1].Truth() && repo != "" {
							return starlark.None, nil
						}
						continue
					}
					ext.direct = append(ext.direct, pair)
				}
				return starlark.None, add(name, repoImport{name: name, ext: ext})
			}), nil
		case "use_extension":
			ext := &extension{Struct: record("extension_proxy", nil), from: repo}
			if err := unpack("extension_bzl_file", &ext.file, "extension_name", &ext.symbol, "dev_dependency?", &ext.dev); err != nil {
				return nil, err
			}
			ext.ignored = repo != "" && ext.dev
			if !ext.ignored {
				m.uses = append(m.uses, ext)
			}
			return ext, nil
		case "use_repo", "override_repo", "inject_repo":
			var ext *extension
			if len(args) != 0 {
				ext, _ = args[0].(*extension)
			}
			if ext == nil {
				return nil, fmt.Errorf("%s requires an extension proxy", fn.Name())
			}
			if ext.ignored {
				return starlark.None, nil
			}
			if fn.Name() != "use_repo" {
				inject := fn.Name() == "inject_repo"
				if ext.overrides == nil {
					ext.overrides = map[string]repoRedirect{}
				}
				for _, v := range args[1:] {
					kwargs = append(kwargs, starlark.Tuple{v, v})
				}
				for _, pair := range kwargs {
					name, _ := starlark.AsString(pair[0])
					alias, _ := starlark.AsString(pair[1])
					if !validRepo(name) || !validRepo(alias) || ext.overrides[name].alias != "" {
						return nil, fmt.Errorf("invalid or duplicate %s for %q", fn.Name(), name)
					}
					if _, ok := imports[alias]; !ok {
						return nil, fmt.Errorf("%s: unknown repository @%s", fn.Name(), alias)
					}
					if inject {
						for _, imp := range imports {
							if imp.ext == ext && imp.name == name {
								return nil, fmt.Errorf("cannot inject imported repository @%s", name)
							}
						}
					}
					ext.overrides[name] = repoRedirect{alias, inject}
				}
				return starlark.None, nil
			}
			for _, arg := range args[1:] {
				name, _ := starlark.AsString(arg)
				if err := add(name, repoImport{name: name, ext: ext}); err != nil {
					return nil, err
				}
			}
			for _, pair := range kwargs {
				alias, _ := starlark.AsString(pair[0])
				name, _ := starlark.AsString(pair[1])
				if err := add(alias, repoImport{name: name, ext: ext}); err != nil {
					return nil, err
				}
			}
		case "flag_alias":
			// Aliases affect command-line option parsing, not dependency
			// selection. Don't resolve or materialize the flag's repository.
			var flag string
			if err := unpack("name", &name, "starlark_flag", &flag); err != nil {
				return nil, err
			}
			if name == "" || flag == "" {
				return nil, fmt.Errorf("flag_alias requires a name and a Starlark flag label")
			}
		case "register_toolchains":
			if err := starlark.UnpackArgs(fn.Name(), nil, kwargs, "dev_dependency?", &dev); err != nil {
				return nil, err
			}
			if dev && repo != "" {
				return starlark.None, nil
			}
			for _, v := range args {
				text, ok := starlark.AsString(v)
				if !ok {
					return nil, fmt.Errorf("expected toolchain label")
				}
				m.toolchains = append(m.toolchains, text)
			}
		case "single_version_override", "archive_override":
			return starlark.None, r.pinModule(fn.Name(), args, kwargs)
		default:
			return nil, fmt.Errorf("%s is not supported in the root module", fn.Name())
		}
		return starlark.None, nil
	}
	env := starlark.StringDict{}
	names := []string{"workspace", "local_repository", "register_toolchains"}
	if path.Base(filename) == "MODULE.bazel" {
		names = []string{"module", "bazel_dep", "use_extension", "use_repo", "use_repo_rule", "register_toolchains", "flag_alias"}
		// Dependency MODULE files can override their own dev checkouts,
		// archives and extension imports. Only the root's overrides apply.
		override := call
		if repo != "" {
			override = func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
				return starlark.None, nil
			}
		}
		for _, name := range []string{"local_path_override", "single_version_override", "archive_override", "git_override", "multiple_version_override", "inject_repo", "override_repo"} {
			env[name] = starlark.NewBuiltin(name, override)
		}
	}
	for _, name := range names {
		env[name] = starlark.NewBuiltin(name, call)
	}
	if path.Base(filename) == "MODULE.bazel" {
		return r.execModule(repo, filename, data, env)
	}
	thread := &starlark.Thread{Name: filename}
	thread.Load = func(_ *starlark.Thread, text string) (starlark.StringDict, error) {
		if text != "@bazel_tools//tools/build_defs/repo:http.bzl" {
			return nil, fmt.Errorf("unsupported WORKSPACE load %s", text)
		}
		return httpRules(r.httpArchive(""), r.httpFile("")), nil
	}
	_, err := starlark.ExecFile(thread, filename, data, env)
	return err
}

func (r *resolver) resolve(from, alias string) (string, error) {
	return r.resolveName(from, alias, false)
}

func (r *resolver) resolveName(from, alias string, lazy bool) (string, error) {
	repos := r.a.graph.Repositories
	if alias == "bazel_tools" {
		if bazelToolsRoot() == "" {
			return "", fmt.Errorf("missing FAZEL_BAZEL_TOOLS")
		}
		repos[alias] = &repository{}
		return alias, nil
	}
	imports := r.imports(from)
	imp, ok := imports[alias]
	// Bazel 7's legacy workspace makes @platforms visible to the root
	// even without a direct bazel_dep. Bazel 9 requires an explicit import.
	if !ok && from == "" && alias == "platforms" && r.separator == "~" {
		imp, ok = repoImport{name: "platforms"}, true
	}
	if !ok {
		return "", fmt.Errorf("unknown repository @%s", alias)
	}
	if imp.rootAlias != "" {
		return r.resolveName("", imp.rootAlias, lazy)
	}
	if imp.ext != nil {
		name, err := r.extend(imp, lazy)
		if err == nil && !imp.ext.resolving {
			imports[alias] = repoImport{name: name}
		}
		return name, err
	}
	if lazy {
		return imp.name, nil
	}
	return r.materialize(imp.name, alias)
}

func (r *resolver) materialize(name, alias string) (string, error) {
	repos := r.a.graph.Repositories
	if imp, ok := r.deferred[name]; ok {
		delete(r.deferred, name)
		if repos[name] == nil && r.pending[name] == nil {
			return r.extend(imp, false)
		}
	}
	if generate := r.pending[name]; generate != nil {
		if r.a.progress != nil {
			defer r.a.progress.Activity("Preparing @" + alias)()
		}
		delete(r.pending, name)
		if err := generate(); err != nil {
			return "", fmt.Errorf("@%s: %w", alias, err)
		}
	}
	if name == "" || repos[name] != nil {
		return name, nil
	}
	if dir := r.overrides[name]; dir != "" {
		repos[name] = &repository{Root: dir}
	} else {
		source := r.archives[name]
		if version := r.versions[name]; version != "" {
			var err error
			source, err = r.moduleSource(strings.TrimSuffix(name, r.separator), version)
			if err != nil {
				return "", err
			}
		}
		if source == nil {
			return "", fmt.Errorf("no source for @%s", alias)
		}
		repos[name] = &repository{Archive: source}
		if err := repos[name].materializeArchive(r.a.repositoryCache); err != nil {
			return "", fmt.Errorf("@%s: %w", alias, err)
		}
	}
	if _, module := r.versions[name]; !module {
		r.scopes[name] = r.scopes[""]
	}
	return name, nil
}

func (r *resolver) extend(imp repoImport, lazy bool) (string, error) {
	ext := imp.ext
	from := ext.from
	parent := ""
	if from != "" {
		parent = "external/" + from
	}
	if !lazy && from != "" && strings.HasPrefix(ext.file, "//") {
		if _, err := r.materialize(from, from); err != nil {
			return "", err
		}
	}
	var l label
	if ext.resolving {
		if !lazy || ext.loading == nil {
			return "", fmt.Errorf("repository cycle loading %s", ext.file)
		}
		l = *ext.loading
	} else {
		ext.resolving = true
		defer func() { ext.resolving, ext.loading = false, nil }()
		var err error
		l, err = r.a.parseLabelMode(parent, ext.file, lazy)
		if err != nil {
			return "", err
		}
		// Only a running implementation can legitimately refer to its own
		// generated labels. A cycle while mapping aliases has no such base.
		if !lazy {
			ext.loading = &l
		}
	}
	owner, _ := splitRepository(l.pkg)
	symbol := ext.symbol
	prefix := r.extensionPrefix(owner, symbol)
	if ext.direct != nil {
		owner, prefix = from, r.directPrefix(from, symbol)
	}
	name := prefix + imp.name
	key := prefix
	if ext.direct != nil {
		key = name
	} else if err := r.prepareRedirects(l, prefix, symbol); err != nil {
		return "", err
	}
	// Label construction needs only the canonical mapping. For example,
	// rules_go exports a list of nogo analyzers from Gazelle's go_deps.
	// Loading go:def.bzl must not run Gazelle or fetch an SDK for them.
	if lazy {
		if dest := r.redirects[prefix][imp.name]; dest.alias != "" && !dest.inject {
			return r.resolveName("", dest.alias, true)
		}
		if !r.extensions[key] {
			if r.deferred == nil {
				r.deferred = make(map[string]repoImport)
			}
			r.deferred[name] = imp
		}
		return name, nil
	}
	if !r.extensions[key] {
		if r.a.progress != nil {
			defer r.a.progress.Activity("Loading " + ext.file + "%" + ext.symbol)()
		}
		r.extensions[key] = true
		p := r.a.newLoader(parent)
		p.env["repository_rule"] = starlark.NewBuiltin("repository_rule", r.repositoryRule(prefix, p))
		p.httpRules = httpRules(r.httpArchive(prefix), r.httpFile(prefix))
		native := starlark.StringDict{}
		p.env["native"].(*starlarkstruct.Struct).ToStringDict(native)
		native["existing_rule"] = starlark.NewBuiltin("existing_rule", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			p.dynamicRepo = true
			var name string
			if err := starlark.UnpackArgs("existing_rule", args, kwargs, "name", &name); err != nil {
				return nil, err
			}
			if r.pending[prefix+name] == nil && r.a.graph.Repositories[prefix+name] == nil {
				return starlark.None, nil
			}
			d := starlark.NewDict(1)
			d.SetKey(starlark.String("name"), starlark.String(name))
			d.Freeze()
			return d, nil
		})
		p.env["native"] = record("native", native)
		mod, err := p.load(parent, ext.file)
		if err != nil {
			return "", err
		}
		if err := r.invokeExtension(p, l, ext, mod); err != nil {
			return "", err
		}
		if ext.direct != nil {
			r.scopes[name] = r.scopes[owner]
		} else if err := r.mapExtensionRepos(prefix, symbol, r.imports(owner)); err != nil {
			return "", err
		}
	}
	if ext.direct != nil {
		return r.materialize(name, imp.name)
	}
	if r.scopes[name] == nil {
		return "", fmt.Errorf("%s did not generate @%s", ext.symbol, imp.name)
	}
	return r.resolve(name, imp.name)
}

// The innate extension belongs to the calling module. Bazel 9 splits
// direct repositories by the exported rule name rather than _repo_rules.
func (r *resolver) directPrefix(owner, symbol string) string {
	if r.separator != "+" {
		symbol = "_repo_rules"
	}
	return r.extensionPrefix(owner, symbol)
}

func (r *resolver) extensionPrefix(owner, symbol string) string {
	// Bazel 9 uses the empty canonical name for the root module, e.g.
	// external/+http_jar+formatter. Bazel 7 uses _main~_repo_rules~...
	if owner == "" && r.separator != "+" {
		owner = "_main"
	}
	return owner + r.separator + symbol + r.separator
}

// Repository rule arguments need the root's redirects while the extension
// is running, before we know which siblings it will actually generate.
func (r *resolver) prepareRedirects(file label, prefix, symbol string) error {
	if _, done := r.redirects[prefix]; done {
		return nil
	}
	if r.redirects == nil {
		r.redirects = make(map[string]map[string]repoRedirect)
	}
	var redirects map[string]repoRedirect
	root := r.modules[0]
	for _, use := range root.uses {
		if use.overrides == nil || use.symbol != symbol || !root.usesFile("", use.file, file) {
			continue
		}
		if redirects == nil {
			redirects = make(map[string]repoRedirect)
		}
		for short, dest := range use.overrides {
			if redirects[short].alias != "" {
				return fmt.Errorf("duplicate repository override for @%s", short)
			}
			redirects[short] = dest
		}
	}
	r.redirects[prefix] = redirects
	return nil
}

// A generated BUILD can refer to sibling repositories even if the caller
// didn't import them. Map the names without running the repository rules.
func (r *resolver) mapExtensionRepos(prefix, symbol string, owner map[string]repoImport) error {
	imports := make(map[string]repoImport, len(owner))
	maps.Copy(imports, owner)
	scope := &repoScope{imports}
	add := func(full string) {
		if short, ok := strings.CutPrefix(full, prefix); ok {
			imports[short] = repoImport{name: full}
			r.scopes[full] = scope
		}
	}
	for full := range r.pending {
		add(full)
	}
	for full := range r.a.graph.Repositories {
		add(full)
	}
	for short, dest := range r.redirects[prefix] {
		generated := r.scopes[prefix+short] == scope
		if dest.inject && generated {
			return fmt.Errorf("%s generates @%s; use override_repo instead of inject_repo", symbol, short)
		}
		if !dest.inject && !generated {
			return fmt.Errorf("%s did not generate @%s for override_repo", symbol, short)
		}
		imports[short] = repoImport{rootAlias: dest.alias}
	}
	return nil
}

func (r *resolver) invokeExtension(p *loader, l label, ext *extension, mod starlark.StringDict) error {
	if ext.direct != nil {
		fn, ok := mod[ext.symbol].(starlark.Callable)
		if !ok {
			return fmt.Errorf("unknown repository rule %s", ext.symbol)
		}
		_, err := starlark.Call(p.thread(ext.symbol, p.pkg), fn, nil, ext.direct)
		return err
	}
	def, ok := mod[ext.symbol].(*starlarkstruct.Struct)
	if !ok || def.Constructor() != starlark.String("module_extension") {
		return fmt.Errorf("unknown extension %s", ext.symbol)
	}
	impl, _ := def.Attr("implementation")
	classes, _ := def.Attr("tag_classes")
	fields, err := r.extensionModules(l, ext.symbol, classes.(*starlark.Dict))
	if err != nil {
		return err
	}
	work := repoWork{resolver: r}
	if env, _ := def.Attr("environ"); env != nil {
		if err := work.environ.Unpack(env); err != nil {
			return err
		}
	}
	defer work.close()
	thread := p.thread(ext.symbol, l.pkg)
	fields["extension_metadata"] = starlark.NewBuiltin("extension_metadata", r.extensionMetadata)
	ctx := &moduleContext{Struct: work.context("module_ctx", fields)}
	ctx.facts = sync.OnceValues(func() (starlark.Value, error) {
		v, _ := def.Attr("facts_version")
		var version int32
		if err := starlark.AsInt(v, &version); err != nil {
			return nil, err
		}
		return work.extensionFacts(thread, l, ext.symbol, version)
	})
	result, err := starlark.Call(thread, impl.(starlark.Callable), starlark.Tuple{ctx}, nil)
	if meta, ok := result.(*extensionMetadata); ok && err == nil {
		return meta.validate(r, l, ext.symbol)
	}
	return err
}

// Extensions that don't request facts shouldn't depend on a lockfile, or
// pay for a second remote graph lookup just to check that it's absent.
type moduleContext struct {
	*starlarkstruct.Struct
	facts func() (starlark.Value, error)
}

func (c *moduleContext) AttrNames() []string { return append(c.Struct.AttrNames(), "facts") }

func (c *moduleContext) Attr(name string) (starlark.Value, error) {
	if name == "facts" {
		return c.facts()
	}
	return c.Struct.Attr(name)
}

const moduleLock = "MODULE.bazel.lock"

func readModuleLock() ([]byte, string, error) {
	data, err := os.ReadFile(moduleLock)
	if os.IsNotExist(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return data, cache.Digest(data), nil
}

type lockFacts struct {
	Facts         map[string]json.RawMessage
	FactsVersions map[string]int32
}

func parseLockFacts(data []byte) (*lockFacts, error) {
	var lock lockFacts
	if data != nil {
		if err := json.Unmarshal(data, &lock); err != nil {
			return nil, fmt.Errorf("%s: %w", moduleLock, err)
		}
	}
	return &lock, nil
}

type factInput struct {
	Version int32
	Digest  string
}

type factInputs map[string]factInput

// Missing versions default to zero. On a schema mismatch Bazel exposes an
// empty dictionary, so edits to incompatible facts don't affect this graph.
func (inputs factInputs) observe(lock *lockFacts, key string, version int32) json.RawMessage {
	var raw json.RawMessage
	if lock.FactsVersions[key] == version {
		raw = lock.Facts[key]
	}
	inputs[key] = factInput{version, cache.Digest(raw)}
	return raw
}

// The lockfile can also contain large repository specifications and facts
// for unrelated languages. Track only the dictionary exposed to this usage.
func (w *repoWork) extensionFacts(thread *starlark.Thread, l label, symbol string, version int32) (starlark.Value, error) {
	if w.facts == nil {
		data, digest, err := readModuleLock()
		if err != nil {
			return nil, err
		}
		w.facts, err = parseLockFacts(data)
		if err != nil {
			return nil, err
		}
		w.lockDigest = digest
		w.a.graph.ExtensionFacts = make(factInputs)
	}
	repo, pkg := splitRepository(l.pkg)
	key := label{pkg, l.name}.String() + "%" + symbol
	if repo != "" {
		// Bazel introduced facts after switching canonical names to '+'.
		key = "@@" + strings.ReplaceAll(repo, "~", "+") + key
	}
	var facts starlark.Value = starlark.NewDict(0)
	if raw := w.a.graph.ExtensionFacts.observe(w.facts, key, version); raw != nil {
		var err error
		facts, err = starlark.Call(thread, starlarkjson.Module.Members["decode"], starlark.Tuple{starlark.String(raw)}, nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", moduleLock, key, err)
		}
	}
	facts.Freeze()
	return facts, nil
}

func moduleExtension(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var impl starlark.Callable
	classes := starlark.NewDict(0)
	var doc string
	// Both host axes already participate in the analysis cache key.
	var osDependent, archDependent bool
	var version int32
	env := starlark.NewList(nil)
	if err := starlark.UnpackArgs("module_extension", args, kwargs, "implementation", &impl, "tag_classes?", &classes, "doc?", &doc,
		"environ?", &env, "os_dependent?", &osDependent, "arch_dependent?", &archDependent, "facts_version?", &version); err != nil {
		return nil, err
	}
	if version < 0 {
		return nil, fmt.Errorf("facts_version must be non-negative, got %d", version)
	}
	return record("module_extension", starlark.StringDict{
		"implementation": impl, "tag_classes": classes, "environ": env, "facts_version": starlark.MakeInt(int(version)),
	}), nil
}

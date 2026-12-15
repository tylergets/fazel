package build

import (
	"encoding/json"
	"maps"
	"os"
	"path"
	"runtime"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

var reproducibleRepo = record("repo_metadata", starlark.StringDict{"reproducible": starlark.True})

func repoMetadata(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var reproducible bool
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "reproducible?", &reproducible); err != nil {
		return nil, err
	}
	if reproducible {
		return reproducibleRepo, nil
	}
	return record("repo_metadata", starlark.StringDict{"reproducible": starlark.False}), nil
}

// A MODULE edit invalidates the graph, but most package imports still have
// the same implementation and arguments. Hash the extension's loaded code
// once, including the labels resolved while initializing its globals.
func (p *loader) repositoryKey(impl starlark.Callable, attrs starlark.StringDict, environ stringList) string {
	fn, ok := impl.(*starlark.Function)
	// Nested functions can capture values outside the loaded module.
	if !ok || fn.Position().Col != 1 || p.modules[fn.Position().Filename()][fn.Name()] != fn {
		return ""
	}
	if p.repoCode == "" {
		modules := make(map[string]string, len(p.modules))
		for name := range p.modules {
			modules[name] = p.a.graph.Modules[name]
		}
		p.repoCode = cache.Key("repo-code-v3", []any{p.pkg, p.a.bazelVersion, runtime.GOOS, runtime.GOARCH, modules, p.repoLabels})
	}
	env := make(map[string]string, len(environ)+2)
	for _, name := range environ {
		env[name] = environmentKey(name)
	}
	repositoryToolPath(env)
	// Older readers do not validate external repository dependencies.
	return cache.Key("repo-call-v6", []any{p.repoCode, fn.Position().String(), attrs.String(), environ, env})
}

func repositoryToolPath(env map[string]string) string {
	key := "FAZEL_TOOL_PATH"
	env[key] = environmentKey(key)
	if os.Getenv(key) == "" {
		key = "PATH"
		env[key] = environmentKey(key)
	}
	return os.Getenv(key)
}

type repoLabel struct {
	Package, Text, Resolved string
}

type repoToolInput struct {
	Package, Name, Digest string
}

type repoInputs struct {
	Labels   []repoLabel
	Tools    []repoToolInput
	Env      map[string]string `json:",omitempty"`
	Sources  map[string]string `json:",omitempty"` // workspace reads, including absent patches
	Trees    map[string]string `json:",omitempty"` // canonical repo -> immutable tree key
	Which    map[string]string `json:",omitempty"` // executable searches, including misses
	Executed bool
}

type repoRecord struct {
	Inputs repoInputs
	Files  map[string]repoFile
}

// A tool built from a vendored repository can watch thousands of files.
// One immutable tree identity covers the files, missing paths and working
// directory together. Local overrides still need full graph validation.
func (w *repoWork) trackTree(name string) {
	r := w.a.graph.Repositories[name]
	if r == nil || r.localRoot == "" || !r.Archive.pinned() && r.Generated == nil {
		w.dynamicInputs = true
		return
	}
	if w.inputs.Trees == nil {
		w.inputs.Trees = map[string]string{}
	}
	w.inputs.Trees[name] = path.Base(r.localRoot)
}

// Keep large bootstrap binaries out of JSON and use their digests when
// naming the generated tree. The original map still owns the actual bytes.
func generatedManifest(files map[string]repoFile) map[string]repoFile {
	var compact map[string]repoFile
	for name, file := range files {
		if len(file.Data) < largeLiteral {
			continue
		}
		if compact == nil {
			compact = maps.Clone(files)
		}
		file.Blob, file.Data = cache.Digest(file.Data), nil
		compact[name] = file
	}
	if compact != nil {
		return compact
	}
	return files
}

// Only reuse successful, explicitly reproducible imports with pinned
// downloads or tools run against immutable dependencies.
func (w *repoWork) remember(key string, repo *repository) {
	if key == "" || w.dynamicInputs || len(repo.Generated) == 0 ||
		len(w.downloads) == 0 && (!w.inputs.Executed || len(w.inputs.Trees) == 0) {
		return
	}
	local := cache.Store{Dir: w.a.store.Dir}
	files := generatedManifest(repo.Generated)
	for name, file := range files {
		if file.Blob != "" {
			local.Put(cache.Key("repository-file", file.Blob), repo.Generated[name].Data)
		}
	}
	data, err := json.Marshal(repoRecord{w.inputs, files})
	if err == nil {
		local.Put(key, data)
	}
}

func (w *repoWork) reuse(key string) *repository {
	if key == "" {
		return nil
	}
	local := cache.Store{Dir: w.a.store.Dir}
	data, ok := local.Get(key)
	var cached repoRecord
	if !ok || json.Unmarshal(data, &cached) != nil || len(cached.Files) == 0 {
		return nil
	}
	for name, digest := range cached.Inputs.Env {
		if environmentKey(name) != digest {
			return nil
		}
		w.a.graph.RepoEnv[name] = digest
	}
	// Recheck the patch before resolving its tools. A miss must not add
	// stale watched paths to the new graph.
	for name, want := range cached.Inputs.Sources {
		data, err := os.ReadFile(name)
		if os.IsNotExist(err) && want == "" {
			continue
		}
		if err != nil || cache.Digest(data) != want {
			return nil
		}
	}
	for name, want := range cached.Inputs.Which {
		_, got, err := findRepoTool(repositoryToolPath(w.a.graph.RepoEnv), name, w.a.store.Dir)
		if err != nil || got != want {
			return nil
		}
	}
	// Resolve apparent names again so overrides take effect and sibling
	// tool repositories are present in the new graph, including on HTTP.
	for _, dep := range cached.Inputs.Labels {
		l, err := w.a.parseLabel(dep.Package, dep.Text)
		if err != nil || l.String() != dep.Resolved {
			return nil
		}
	}
	for name, want := range cached.Inputs.Trees {
		if _, err := w.materialize(name, name); err != nil {
			return nil
		}
		r := w.a.graph.Repositories[name]
		if r == nil || r.ensureFiles(w.a.repositoryCache) != nil || path.Base(r.localRoot) != want {
			return nil
		}
	}
	for _, tool := range cached.Inputs.Tools {
		repo, _ := splitRepository(tool.Package)
		if repo != "" && w.a.graph.Repositories[repo] == nil {
			return nil
		}
		if _, err := w.resolveTool(labelValue{label{tool.Package, tool.Name}}); err != nil ||
			w.a.graph.RepoTools[path.Join(tool.Package, tool.Name)] != tool.Digest {
			return nil
		}
	}
	if cached.Inputs.Executed {
		repositoryToolPath(w.a.graph.RepoEnv)
	}
	// Compute the tree key while the manifest is compact. GetOutput checks
	// each binary's digest and the key-bound checksum in the same pass.
	tree := cache.Key("generated-repo", cached.Files)
	for name, file := range cached.Files {
		if file.Blob != "" {
			var digest string
			raw, ok := local.GetOutput(cache.Key("repository-file", file.Blob), &cache.Output{Digest: &digest})
			if !ok || digest != file.Blob {
				return nil
			}
			file.Data, file.Blob = raw, ""
			cached.Files[name] = file
		}
	}
	repo := &repository{Generated: cached.Files}
	if err := repo.publishGenerated(w.a.repositoryCache, tree); err != nil {
		return nil
	}
	for name, digest := range cached.Inputs.Sources {
		w.trackSource(name, digest)
	}
	for name, digest := range cached.Inputs.Which {
		w.trackTool(name, digest)
	}
	return repo
}

package build

import (
	"encoding/json"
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
	// Older readers do not validate workspace reads and executable searches.
	return cache.Key("repo-call-v5", []any{p.repoCode, fn.Position().String(), attrs.String(), environ, env})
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
	Which    map[string]string `json:",omitempty"` // executable searches, including misses
	Executed bool
}

type repoRecord struct {
	Inputs repoInputs
	Files  map[string]repoFile
}

// Only retain successful, explicitly reproducible imports with pinned
// downloads. External source reads and unpinned metadata still require
// the complete analysis graph's input validation.
func (w *repoWork) remember(key string, repo *repository) {
	if key == "" || w.dynamicInputs || len(w.downloads) == 0 || len(repo.Generated) == 0 {
		return
	}
	data, err := json.Marshal(repoRecord{w.inputs, repo.Generated})
	if err == nil {
		cache.Store{Dir: w.a.store.Dir}.Put(key, data)
	}
}

func (w *repoWork) reuse(key string) *repository {
	if key == "" {
		return nil
	}
	data, ok := cache.Store{Dir: w.a.store.Dir}.Get(key)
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
	repo := &repository{Generated: cached.Files}
	if err := repo.materializeGenerated(w.a.repositoryCache); err != nil {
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

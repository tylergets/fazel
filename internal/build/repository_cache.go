package build

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"runtime"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

var reproducibleRepo = record("repo_metadata", starlark.StringDict{"reproducible": starlark.True})

func repoMetadata(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(args) != 0 {
		return nil, fmt.Errorf("%s requires named arguments", fn.Name())
	}
	var reproducible bool
	var attrs *starlark.Dict
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "reproducible?", &reproducible, "attrs_for_reproducibility?", &attrs); err != nil {
		return nil, err
	}
	// These are suggested pins for a future call, not a promise about this
	// result. Only an explicit reproducible=True permits repository reuse.
	if attrs != nil && attrs.Len() != 0 {
		if reproducible {
			return nil, fmt.Errorf("attrs_for_reproducibility can only be specified if reproducible is False")
		}
		for _, key := range attrs.Keys() {
			if _, ok := key.(starlark.String); !ok {
				return nil, fmt.Errorf("attrs_for_reproducibility: got %s key, want string", key.Type())
			}
		}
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
	// Older recipes can omit download mirrors needed by another worker.
	return cache.Key("repo-call-v10", []any{p.repoCode, fn.Position().String(), attrs.String(), environ, env})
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
	Paths    repoPaths         `json:",omitempty"` // workspace path predicates
	Trees    map[string]string `json:",omitempty"` // canonical repo -> immutable tree key
	Which    map[string]string `json:",omitempty"` // executable searches, including misses
	Executed bool
}

type repoRecord struct {
	Inputs  repoInputs
	Files   map[string]repoFile `json:",omitempty"`
	Archive *archiveSource      `json:",omitempty"`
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
	if key == "" || w.dynamicInputs {
		return
	}
	local := cache.Store{Dir: w.a.store.Dir}
	record := repoRecord{Inputs: w.inputs}
	if repo.Archive != nil {
		// Repeating an SDK walk after a BUILD edit can require a whole
		// second extraction. Keep the final recipe, never the SDK bytes.
		if !w.walked || !repo.Archive.pinned() || w.inputs.Executed {
			return
		}
		root, err := os.Getwd()
		if err != nil {
			return
		}
		for _, file := range repo.Archive.Files {
			if len(file.Data) >= largeLiteral || file.Metadata != nil ||
				bytes.Contains(file.Data, []byte(w.a.store.Dir)) || bytes.Contains(file.Data, []byte(root)) {
				return
			}
		}
		record.Archive = repo.Archive
	} else {
		if len(repo.Generated) == 0 || len(w.downloads) == 0 && (!w.inputs.Executed || len(w.inputs.Trees) == 0) {
			return
		}
		record.Files = generatedManifest(repo.Generated)
		for name, file := range record.Files {
			if file.Blob != "" {
				local.Put(cache.Key("repository-file", file.Blob), repo.Generated[name].Data)
			}
		}
	}
	data, err := json.Marshal(record)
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
	if !ok || json.Unmarshal(data, &cached) != nil || !cached.Inputs.Paths.valid() {
		return nil
	}
	repo := &repository{Generated: cached.Files, Archive: cached.Archive}
	if cached.Archive != nil {
		if !cached.Archive.pinned() || !repo.archiveReady(w.a.store.Dir) {
			return nil
		}
	} else if len(cached.Files) == 0 {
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
	if cached.Archive == nil {
		if err := repo.materializeGenerated(w.a.repositoryCache); err != nil {
			return nil
		}
	}
	for name, digest := range cached.Inputs.Sources {
		w.trackSource(name, digest)
	}
	for name, kind := range cached.Inputs.Paths {
		w.trackPath(name, kind)
	}
	for name, digest := range cached.Inputs.Which {
		w.trackTool(name, digest)
	}
	return repo
}

// Bootstrap tools that never enter the execution graph need only a verified
// path. Reuse their local file identities, and repair damaged copies from
// the checksummed payload or the original bytes after a rule rerun.
func (r *repository) prepareGenerated(local cache.Store, manifest map[string]repoFile, published bool) error {
	for name, entry := range manifest {
		if entry.Blob == "" {
			continue
		}
		if !validRepoFile(name) {
			return fmt.Errorf("invalid generated repository path %q", name)
		}
		file := r.Generated[name]
		src := path.Join(r.localRoot, name)
		if published {
			if info, err := os.Lstat(src); err == nil && info.Mode().IsRegular() && info.Mode()&0111 == entry.Exec {
				if got, err := fileDigest(src, info, local.Dir); err == nil && got == entry.Blob {
					continue
				}
			}
		}
		if file.Blob != "" {
			var digest string
			raw, ok := local.GetOutput(cache.Key("repository-file", file.Blob), &cache.Output{Digest: &digest})
			if !ok || digest != file.Blob {
				return fmt.Errorf("missing or corrupt generated repository file %s", name)
			}
			file.Data, file.Blob = raw, ""
			r.Generated[name] = file
		}
		if published {
			if err := cache.WriteFile(src, file.Data, 0444|file.Exec&0111); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only physical consumers need the payload in a portable analysis record.
// Do not publish a tree that changed after its identity was checked.
func (r *repository) retainGeneratedPayloads() error {
	for name, file := range r.Generated {
		if file.Blob == "" {
			continue
		}
		data, err := os.ReadFile(path.Join(r.localRoot, name))
		if err != nil {
			return err
		}
		if cache.Digest(data) != file.Blob {
			return fmt.Errorf("generated repository file %s changed during analysis", name)
		}
		file.Data, file.Blob = data, ""
		r.Generated[name] = file
	}
	return nil
}

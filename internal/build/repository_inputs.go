package build

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

// A label can name a tool, a lockfile or a file that doesn't exist yet.
// Resolve its path now; record the appropriate dependency on first use.
type repoSource struct {
	work     *repoWork
	label    labelValue
	filename string
}

func (s repoSource) Type() string          { return "path" }
func (s repoSource) String() string        { return s.filename }
func (s repoSource) Freeze()               {}
func (s repoSource) Truth() starlark.Bool  { return true }
func (s repoSource) Hash() (uint32, error) { return starlark.String(s.filename).Hash() }
func (s repoSource) AttrNames() []string {
	return []string{"basename", "dirname", "exists", "get_child"}
}
func (s repoSource) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(filepath.Base(s.filename)), nil
	case "dirname":
		// Gazelle locates GOROOT from an SDK's ROOT label and reads
		// siblings of go.mod. Keep the logical repository identity so
		// subsequent reads are tracked under the same canonical name.
		repo, rel := splitRepository(path.Join(s.label.pkg, s.label.name))
		if rel == "" {
			return parentPath(s.filename).Attr(name)
		}
		if repo == "" {
			return workspacePath{s.work, rel}.Attr(name)
		}
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		return s.work.source(labelValue{label{"external/" + repo, dir}})
	case "get_child":
		return starlark.NewBuiltin(name, getChild).BindReceiver(s), nil
	case "exists":
		return s.observe()
	}
	return nil, nil
}

func (w *repoWork) source(l labelValue) (repoSource, error) {
	if repo, _ := splitRepository(l.pkg); repo != "" {
		if _, err := w.materialize(repo, repo); err != nil {
			return repoSource{}, err
		}
		if err := w.a.graph.Repositories[repo].ensureFiles(w.a.repositoryCache); err != nil {
			return repoSource{}, err
		}
	}
	// Repository rules resolve labels as paths, not configured targets.
	// For example, a lockfile can name a patch below another BUILD file.
	name := w.a.graph.Repositories.sourcePath(path.Join(l.pkg, l.name))
	if name == "" {
		return repoSource{}, fmt.Errorf("no filesystem path for %s", l)
	}
	filename, err := filepath.Abs(name)
	return repoSource{w, l, filename}, err
}

func (w *repoWork) trackSource(name, digest string) {
	if !strings.HasPrefix(name, "external/") {
		if w.a.watched == nil {
			w.a.watched = make(map[string]string)
		}
		w.a.watched[name] = digest
		if !w.module {
			if w.inputs.Sources == nil {
				w.inputs.Sources = make(map[string]string)
			}
			w.inputs.Sources[name] = digest
		}
	} else {
		w.dynamicInputs = true
	}
	if digest == "" {
		if w.a.graph.MissingFiles == nil {
			w.a.graph.MissingFiles = make(map[string]bool)
		}
		w.a.graph.MissingFiles[name] = true
	} else {
		w.a.graph.Modules[name] = digest
	}
}

func (w *repoWork) trackExistence(name string, exists bool) {
	w.dynamicInputs = true
	g := &w.a.graph
	if g.RepoExists == nil {
		g.RepoExists = map[string]bool{}
	}
	g.RepoExists[name] = exists
}

func (s repoSource) observe() (starlark.Bool, error) {
	w := s.work
	name := path.Join(s.label.pkg, s.label.name)
	g := &w.a.graph
	if digest := g.Modules[name]; digest != "" {
		w.trackSource(name, digest)
		return true, nil
	}
	data, err := os.ReadFile(s.filename)
	if os.IsNotExist(err) {
		w.trackSource(name, "")
		return false, nil
	}
	if err != nil {
		if info, statErr := os.Stat(s.filename); statErr == nil && info.IsDir() {
			// Track local directory existence without reading its contents.
			// Pinned directories follow their repository recipe.
			if src := g.Repositories.sourcePath(name); !filepath.IsAbs(src) {
				w.trackExistence(src, true)
			} else {
				w.dynamicInputs = true
			}
			return true, nil
		}
		return false, err
	}
	w.trackSource(name, cache.Digest(data))
	return true, nil
}

func (w *repoWork) watch(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "path", &value); err != nil {
		return nil, err
	}
	if p, ok := value.(workspacePath); ok && p.name != "" {
		value = labelValue{label{"", p.name}}
	}
	src, ok := value.(repoSource)
	if l, label := value.(labelValue); label {
		var err error
		src, err = w.source(l)
		if err != nil {
			return nil, err
		}
	} else if !ok {
		return nil, fmt.Errorf("watch requires a label or source path")
	}
	_, err := src.observe()
	return starlark.None, err
}

func (w *repoWork) getenv(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var key string
	var fallback starlark.Value = starlark.None
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "name", &key, "default?", &fallback); err != nil {
		return nil, err
	}
	if value, ok := w.lookupEnv(key); ok {
		return starlark.String(value), nil
	}
	return fallback, nil
}

func (w *repoWork) lookupEnv(key string) (string, bool) {
	if w.inputs.Env == nil {
		w.inputs.Env = map[string]string{}
	}
	digest := environmentKey(key)
	w.a.graph.RepoEnv[key] = digest
	w.inputs.Env[key] = digest
	return os.LookupEnv(key)
}

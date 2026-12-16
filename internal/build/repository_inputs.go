package build

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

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
	return []string{"basename", "dirname", "exists", "get_child", "is_dir"}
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
	case "is_dir":
		logical := path.Join(s.label.pkg, s.label.name)
		if src := s.work.a.graph.Repositories.sourcePath(logical); !filepath.IsAbs(src) {
			return s.work.workspaceStat(src, name)
		}
		repo, _ := splitRepository(logical)
		s.work.trackTree(repo)
		kind, err := pathKind(os.Stat(s.filename))
		return starlark.Bool(kind == repoDirectory), err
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
		w.trackTree(repo)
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

// A repository may stringify a label path, append a sibling, or pass it
// through another repository's configuration file (e.g. Gazelle's GOROOT).
// Recover the logical name so graph validation never uses a worker's path.
func (w *repoWork) absoluteSource(filename string) (repoSource, error) {
	if src, ok := w.sources[filename]; ok {
		return src, nil
	}
	if !filepath.IsAbs(filename) || filepath.Clean(filename) != filename {
		return repoSource{}, fmt.Errorf("invalid absolute source path %q", filename)
	}
	for name, r := range w.a.graph.Repositories {
		if r.localRoot == "" {
			continue
		}
		if rel, ok := strings.CutPrefix(filename, r.localRoot+"/"); ok && validTargetName(rel) {
			return repoSource{w, labelValue{label{"external/" + name, rel}}, filename}, nil
		}
	}
	root, err := os.Getwd()
	if err != nil {
		return repoSource{}, err
	}
	rel, err := filepath.Rel(root, filename)
	if err != nil || !validTargetName(rel) || strings.HasPrefix(rel, "external/") {
		return repoSource{}, fmt.Errorf("path outside workspace or materialized repositories: %q", filename)
	}
	return repoSource{w, labelValue{label{"", rel}}, filename}, nil
}

func (a *analyzer) watchRoot(name, digest string) {
	if a.watched == nil {
		a.watched = make(map[string]string)
	}
	a.watched[name] = digest
}

func (w *repoWork) trackSource(name, digest string) {
	if !strings.HasPrefix(name, "external/") {
		w.a.watchRoot(name, digest)
		if !w.module {
			if w.inputs.Sources == nil {
				w.inputs.Sources = make(map[string]string)
			}
			w.inputs.Sources[name] = digest
		}
	} else {
		repo, _ := splitRepository(name)
		w.trackTree(repo)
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

// Both path predicates follow symlinks. Record the kind, not just existence:
// Gazelle treats a BUILD directory differently from a BUILD file.
type repoPathKind byte
type repoPaths map[string]repoPathKind

const (
	repoMissing repoPathKind = iota
	repoFilePath
	repoDirectory
)

func pathKind(info os.FileInfo, err error) (repoPathKind, error) {
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return repoMissing, nil
	}
	if err != nil {
		return repoMissing, err
	}
	if info.IsDir() {
		return repoDirectory, nil
	}
	return repoFilePath, nil
}

func (p repoPaths) valid() bool {
	for name, want := range p {
		if !validTargetName(name) {
			return false
		}
		if kind, err := pathKind(os.Stat(name)); err != nil || kind != want {
			return false
		}
	}
	return true
}

func (w *repoWork) trackPath(name string, kind repoPathKind) {
	if w.a.graph.RepoPaths == nil {
		w.a.graph.RepoPaths = repoPaths{}
	}
	w.a.graph.RepoPaths[name] = kind
	if !w.module {
		if w.inputs.Paths == nil {
			w.inputs.Paths = repoPaths{}
		}
		w.inputs.Paths[name] = kind
	}
}

func (w *repoWork) workspaceStat(name, attr string) (starlark.Bool, error) {
	kind, err := pathKind(os.Stat(name))
	if err != nil {
		return false, err
	}
	w.trackPath(name, kind)
	return kind.matches(attr), nil
}

func (k repoPathKind) matches(attr string) starlark.Bool {
	if attr == "is_dir" {
		return starlark.Bool(k == repoDirectory)
	}
	return starlark.Bool(k != repoMissing)
}

func (s repoSource) observe() (starlark.Bool, error) {
	w := s.work
	name := path.Join(s.label.pkg, s.label.name)
	g := &w.a.graph
	if digest := g.Modules[name]; digest != "" {
		w.trackSource(name, digest)
		return true, nil
	}
	info, err := os.Stat(s.filename)
	if os.IsNotExist(err) {
		w.trackSource(name, "")
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		// Pinned directories follow their repository recipe.
		if src := g.Repositories.sourcePath(name); !filepath.IsAbs(src) {
			w.trackPath(src, repoDirectory)
		} else {
			repo, _ := splitRepository(name)
			w.trackTree(repo)
		}
		return true, nil
	}
	var memoDir string
	if repo, _ := splitRepository(name); repo != "" {
		if r := g.Repositories[repo]; r != nil && r.localRoot != "" {
			memoDir = w.a.store.Dir
		}
	}
	digest, err := fileDigest(s.filename, info, memoDir)
	if err != nil {
		return false, err
	}
	w.trackSource(name, digest)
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
	var src repoSource
	var err error
	switch v := value.(type) {
	case repoSource:
		src = v
	case labelValue:
		src, err = w.source(v)
	case starlark.String:
		src, err = w.absoluteSource(string(v))
	default:
		return nil, fmt.Errorf("watch requires a label or source path")
	}
	if err != nil {
		return nil, err
	}
	_, err = src.observe()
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
	value, ok := os.LookupEnv(key)
	// Immutable SDK repositories cannot point into a particular worker's
	// home directory. Use rules_python's documented no-bytecode mode unless
	// the caller explicitly configured its cache.
	if key == "RULES_PYTHON_PYCACHE_DIR" && !ok {
		return os.DevNull, true
	}
	return value, ok
}

package build

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

// Keep declared environment entries enumerable. Direct lookups of other
// variables (including absent ones) become graph inputs on demand.
type repoEnvironment struct {
	*starlark.Dict
	work *repoWork
}

func (env *repoEnvironment) Attr(name string) (starlark.Value, error) {
	if name == "get" {
		return starlark.NewBuiltin("get", env.work.getenv), nil
	}
	return env.Dict.Attr(name)
}

func (env *repoEnvironment) Get(key starlark.Value) (starlark.Value, bool, error) {
	name, ok := starlark.AsString(key)
	if !ok {
		return nil, false, nil
	}
	value, found := env.work.lookupEnv(name)
	return starlark.String(value), found, nil
}

type repoExecutable string

func (p repoExecutable) Type() string          { return "path" }
func (p repoExecutable) String() string        { return string(p) }
func (p repoExecutable) Freeze()               {}
func (p repoExecutable) Truth() starlark.Bool  { return true }
func (p repoExecutable) Hash() (uint32, error) { return starlark.String(p).Hash() }
func (p repoExecutable) AttrNames() []string   { return []string{"basename", "exists"} }
func (p repoExecutable) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(filepath.Base(string(p))), nil
	case "exists":
		return starlark.True, nil
	}
	return nil, nil
}

// Re-run the actual search on graph hits: a new executable in a directory
// earlier on PATH changes the result without changing PATH itself.
func findRepoTool(search, name, cacheDir string) (string, string, error) {
	// bazel_lib uses BAZEL_SH for patch commands when the caller supplies
	// it. Track that executable just as we track a shell found on PATH.
	if filepath.IsAbs(name) && name == os.Getenv("BAZEL_SH") {
		search, name = filepath.Dir(name), filepath.Base(name)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return "", "", fmt.Errorf("expected a program name, got %q", name)
	}
	for _, dir := range filepath.SplitList(search) {
		if !filepath.IsAbs(dir) {
			continue
		}
		filename := filepath.Join(dir, name)
		info, err := os.Stat(filename)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
			continue
		}
		digest, err := fileDigest(filename, info, cacheDir)
		if err != nil {
			return "", "", err
		}
		return filename, cache.Key("which", []string{filename, digest}), nil
	}
	return "", "", nil
}

func (w *repoWork) lookupTool(name string) (string, error) {
	tool, digest, err := findRepoTool(repositoryToolPath(w.a.graph.RepoEnv), name, w.a.store.Dir)
	if err != nil {
		return "", err
	}
	w.trackTool(name, digest)
	return tool, nil
}

func (w *repoWork) trackTool(name, digest string) {
	g := &w.a.graph
	if g.RepoWhich == nil {
		g.RepoWhich = map[string]string{}
	}
	g.RepoWhich[name] = digest
	if !w.module {
		if w.inputs.Which == nil {
			w.inputs.Which = make(map[string]string)
		}
		w.inputs.Which[name] = digest
	}
}

func (w *repoWork) which(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "program", &name); err != nil {
		return nil, err
	}
	tool, err := w.lookupTool(name)
	if tool == "" {
		return starlark.None, err
	}
	return repoExecutable(tool), nil
}

// Workspace paths are read-only inputs, never destinations for file/delete.
// Unlike labels, they may cross package boundaries or name directories.
type workspacePath struct {
	work *repoWork
	name string
}

func (w *repoWork) workspacePath(name string) (workspacePath, error) {
	if !validPath(name) || strings.HasPrefix(name, "external/") {
		return workspacePath{}, fmt.Errorf("invalid workspace path %q", name)
	}
	return workspacePath{w, name}, nil
}

func (p workspacePath) Type() string { return "path" }
func (p workspacePath) String() string {
	name, _ := filepath.Abs(p.name)
	return name
}
func (p workspacePath) Freeze()               {}
func (p workspacePath) Truth() starlark.Bool  { return true }
func (p workspacePath) Hash() (uint32, error) { return starlark.String(p.String()).Hash() }
func (p workspacePath) AttrNames() []string {
	return []string{"basename", "dirname", "exists", "get_child"}
}
func (p workspacePath) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(filepath.Base(p.String())), nil
	case "dirname":
		if p.name == "" {
			// Allow lexical traversal to the filesystem root without
			// granting repository reads outside the workspace.
			return parentPath(p.String()).Attr(name)
		}
		dir := filepath.Dir(p.name)
		if dir == "." {
			dir = ""
		}
		return workspacePath{p.work, dir}, nil
	case "exists":
		if p.name == "" {
			return starlark.True, nil
		}
		_, err := os.Stat(p.name)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		p.work.trackExistence(p.name, err == nil)
		return starlark.Bool(err == nil), nil
	case "get_child":
		return starlark.NewBuiltin(name, getChild).BindReceiver(p), nil
	}
	return nil, nil
}

func getChild(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(kwargs) != 0 {
		return nil, fmt.Errorf("get_child accepts only positional arguments")
	}
	if len(args) == 0 {
		return fn.Receiver(), nil
	}
	parts := make([]string, len(args))
	for i, arg := range args {
		s, ok := starlark.AsString(arg)
		if !ok || filepath.IsAbs(s) {
			return nil, fmt.Errorf("get_child requires relative path strings, got %s", arg)
		}
		parts[i] = s
	}
	child := filepath.Join(parts...)
	if child == "" || child == "." {
		return fn.Receiver(), nil
	}
	if !validRepoFile(child) {
		return nil, fmt.Errorf("invalid child path %q", child)
	}
	if p, ok := fn.Receiver().(workspacePath); ok {
		return p.work.workspacePath(filepath.Join(p.name, child))
	}
	if p, ok := fn.Receiver().(repoSource); ok {
		l := p.label
		l.name = filepath.Join(l.name, child)
		return p.work.source(l)
	}
	p := fn.Receiver().(repoPath)
	p.name = filepath.Join(p.name, child)
	return p, nil
}

type parentPath string

func (p parentPath) String() string        { return string(p) }
func (parentPath) Type() string            { return "path" }
func (parentPath) Freeze()                 {}
func (parentPath) Truth() starlark.Bool    { return true }
func (p parentPath) Hash() (uint32, error) { return starlark.String(p).Hash() }
func (parentPath) AttrNames() []string     { return []string{"basename", "dirname"} }
func (p parentPath) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(filepath.Base(string(p))), nil
	case "dirname":
		dir := filepath.Dir(string(p))
		if dir == string(p) {
			return starlark.None, nil
		}
		return parentPath(dir), nil
	}
	return nil, nil
}

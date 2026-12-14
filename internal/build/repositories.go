package build

import (
	"fmt"
	"os"
	"path"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Execution paths always use Bazel's canonical name. Only filesystem reads
// translate them to a checkout, a pinned tool directory or an offline distdir.
type repositories map[string]*repository

type repository struct {
	Root             string            `json:",omitempty"`
	Build            map[string]string `json:",omitempty"`
	Download, SHA256 string            `json:",omitempty"`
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
		return path.Join(os.Getenv("FAZEL_BAZEL_TOOLS"), rel)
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

func (repos repositories) readFile(name string) ([]byte, error) {
	if len(repos) == 0 {
		return os.ReadFile(name)
	}
	repo, rel := splitRepository(name)
	if r := repos[repo]; r != nil && r.Build != nil {
		if content, ok := r.Build[rel]; ok {
			return []byte(content), nil
		}
		return nil, os.ErrNotExist
	}
	return os.ReadFile(repos.sourcePath(name))
}

func validRepo(name string) bool {
	return validPath(name) && !strings.ContainsAny(name, "/~")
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
	if !strings.HasPrefix(text, "@") && !strings.HasPrefix(text, "//") {
		return parseLabel(pkg, text)
	}
	repo, _ := splitRepository(pkg)
	if raw, ok := strings.CutPrefix(text, "@"); ok {
		name, rest, ok := strings.Cut(raw, "//")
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
			repo, err = r.resolve(repo, name)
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
	file, symbol string
	resolving    bool
}

type repoImport struct {
	name string
	ext  *extension
}

type resolver struct {
	a          *analyzer
	imports    map[string]map[string]repoImport
	overrides  map[string]string
	extensions map[string]bool
	toolchains []string
	selected   map[label]starlark.Value
}

func (a *analyzer) resolver() (*resolver, error) {
	if a.repos != nil {
		return a.repos, nil
	}
	r := &resolver{a: a, imports: map[string]map[string]repoImport{}, overrides: map[string]string{}, extensions: map[string]bool{}}
	a.repos = r
	a.graph.Repositories = repositories{}
	a.graph.RepoEnv = map[string]string{}
	for _, filename := range []string{"MODULE.bazel", "WORKSPACE.bazel", "WORKSPACE"} {
		data, err := os.ReadFile(filename)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return r, r.declarations("", filename, data)
	}
	return nil, fmt.Errorf("missing MODULE.bazel or WORKSPACE")
}

func (r *resolver) declarations(repo, filename string, data []byte) error {
	r.a.graph.Modules[filename] = cache.Digest(data)
	imports := map[string]repoImport{}
	r.imports[repo] = imports
	extensions := map[starlark.Value]*extension{}
	add := func(alias string, imp repoImport) error {
		_, exists := imports[alias]
		if !validRepo(alias) || !validRepo(strings.TrimSuffix(imp.name, "~")) || exists {
			return fmt.Errorf("invalid or duplicate repository @%s", alias)
		}
		imports[alias] = imp
		return nil
	}
	call := func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		unpack := func(params ...any) error { return starlark.UnpackArgs(fn.Name(), args, kwargs, params...) }
		var name, version, alias, dir string
		switch fn.Name() {
		case "module", "workspace":
			if err := unpack("name", &name, "version?", &version, "repo_name?", &alias); err != nil {
				return nil, err
			}
			if repo != "" && repo != name+"~" {
				return nil, fmt.Errorf("%s declares unexpected module %q", filename, name)
			}
			if alias == "" {
				alias = name
			}
			imports[alias] = repoImport{name: repo}
		case "bazel_dep":
			if err := unpack("name", &name, "version?", &version, "repo_name?", &alias); err != nil {
				return nil, err
			}
			if alias == "" {
				alias = name
			}
			return starlark.None, add(alias, repoImport{name: name + "~"})
		case "local_path_override", "local_repository":
			key := "module_name"
			if fn.Name() == "local_repository" {
				key = "name"
			}
			if err := unpack(key, &name, "path", &dir); err != nil {
				return nil, err
			}
			if dir == "" || !validRepo(name) || repo != "" {
				return nil, fmt.Errorf("invalid local repository @%s", name)
			}
			if key == "name" {
				if err := add(name, repoImport{name: name}); err != nil {
					return nil, err
				}
			} else {
				name += "~"
			}
			r.overrides[name] = dir
		case "use_extension":
			ext := new(extension)
			if err := unpack("extension_bzl_file", &ext.file, "extension_name", &ext.symbol); err != nil {
				return nil, err
			}
			handle := record("extension_proxy", nil)
			extensions[handle] = ext
			return handle, nil
		case "use_repo":
			if len(args) == 0 || args[0].Type() != "struct" || extensions[args[0]] == nil {
				return nil, fmt.Errorf("use_repo requires an extension proxy")
			}
			ext := extensions[args[0]]
			for _, arg := range args[1:] {
				name, _ := starlark.AsString(arg)
				if err := add(name, repoImport{name, ext}); err != nil {
					return nil, err
				}
			}
			for _, pair := range kwargs {
				alias, _ := starlark.AsString(pair[0])
				name, _ := starlark.AsString(pair[1])
				if err := add(alias, repoImport{name, ext}); err != nil {
					return nil, err
				}
			}
		case "register_toolchains":
			if repo != "" || len(kwargs) != 0 {
				return nil, fmt.Errorf("expected root toolchain labels")
			}
			for _, v := range args {
				text, ok := starlark.AsString(v)
				if !ok {
					return nil, fmt.Errorf("expected toolchain label")
				}
				r.toolchains = append(r.toolchains, text)
			}
		}
		return starlark.None, nil
	}
	env := starlark.StringDict{}
	names := []string{"workspace", "local_repository", "register_toolchains"}
	if path.Base(filename) == "MODULE.bazel" {
		names = []string{"module", "bazel_dep", "local_path_override", "use_extension", "use_repo", "register_toolchains"}
	}
	for _, name := range names {
		env[name] = starlark.NewBuiltin(name, call)
	}
	_, err := starlark.ExecFile(&starlark.Thread{Name: filename}, filename, data, env)
	return err
}

func (r *resolver) resolve(from, alias string) (string, error) {
	repos := r.a.graph.Repositories
	if alias == "bazel_tools" {
		if os.Getenv("FAZEL_BAZEL_TOOLS") == "" {
			return "", fmt.Errorf("missing FAZEL_BAZEL_TOOLS")
		}
		repos[alias] = &repository{}
		return alias, nil
	}
	imp, ok := r.imports[from][alias]
	if !ok {
		return "", fmt.Errorf("unknown repository @%s", alias)
	}
	if imp.ext != nil {
		name, err := r.extend(from, imp)
		if err == nil {
			r.imports[from][alias] = repoImport{name: name}
		}
		return name, err
	}
	name := imp.name
	if name == "" || repos[name] != nil {
		return name, nil
	}
	dir := r.overrides[name]
	if dir == "" {
		return "", fmt.Errorf("@%s requires a local_path_override", alias)
	}
	repos[name] = &repository{Root: dir}
	if strings.HasSuffix(name, "~") {
		filename := path.Join("external", name, "MODULE.bazel")
		data, err := repos.readFile(filename)
		if err != nil {
			return "", err
		}
		if err := r.declarations(name, filename, data); err != nil {
			return "", err
		}
	} else {
		r.imports[name] = r.imports[""]
	}
	return name, nil
}

func (r *resolver) extend(from string, imp repoImport) (string, error) {
	parent := ""
	if from != "" {
		parent = "external/" + from
	}
	ext := imp.ext
	if ext.resolving {
		return "", fmt.Errorf("repository cycle loading %s", ext.file)
	}
	ext.resolving = true
	defer func() { ext.resolving = false }()
	l, err := r.a.parseLabel(parent, ext.file)
	if err != nil {
		return "", err
	}
	owner, _ := splitRepository(l.pkg)
	if owner == "" {
		owner = "_main"
	}
	prefix := owner + "~" + ext.symbol + "~"
	name := prefix + imp.name
	if !r.extensions[prefix] {
		r.extensions[prefix] = true
		p := r.a.newLoader(parent)
		p.env["module_extension"] = starlark.NewBuiltin("module_extension", moduleExtension)
		p.env["repository_rule"] = starlark.NewBuiltin("repository_rule", r.repositoryRule(prefix))
		p.httpFile = starlark.NewBuiltin("http_file", r.httpFile(prefix))
		mod, err := p.load(parent, ext.file)
		if err != nil {
			return "", err
		}
		def, ok := mod[ext.symbol].(*starlarkstruct.Struct)
		if !ok || def.Constructor() != starlark.String("module_extension") {
			return "", fmt.Errorf("unknown extension %s", ext.symbol)
		}
		impl, _ := def.Attr("implementation")
		if _, err := starlark.Call(&starlark.Thread{Name: ext.symbol}, impl.(starlark.Callable), starlark.Tuple{record("module_ctx", nil)}, nil); err != nil {
			return "", err
		}
	}
	if r.a.graph.Repositories[name] == nil {
		return "", fmt.Errorf("%s did not generate @%s", ext.symbol, imp.name)
	}
	return name, nil
}

func moduleExtension(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var impl starlark.Callable
	if err := starlark.UnpackArgs("module_extension", args, kwargs, "implementation", &impl); err != nil {
		return nil, err
	}
	return record("module_extension", starlark.StringDict{"implementation": impl}), nil
}

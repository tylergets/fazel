package build

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

func pythonInternal(packageInfo starlark.Value) starlark.Value {
	fields := starlark.StringDict{
		"PackageSpecificationInfo": packageInfo,
		"is_singleton_depset":      starlark.NewBuiltin("is_singleton_depset", isSingletonDepset),
		"cc_helper": record("cc_helper", starlark.StringDict{
			"is_valid_shared_library_artifact": starlark.NewBuiltin("is_valid_shared_library_artifact", pythonSharedLibrary),
		}),
		"make_runfiles_respect_legacy_external_runfiles":           starlark.NewBuiltin("make_runfiles_respect_legacy_external_runfiles", pythonRunfiles),
		"merge_runfiles_with_generated_inits_empty_files_supplier": starlark.NewBuiltin("merge_runfiles_with_generated_inits_empty_files_supplier", pythonRunfiles),
		"create_repo_mapping_manifest":                             starlark.NewBuiltin("create_repo_mapping_manifest", pythonRepoMapping),
		"get_label_repo_runfiles_path": starlark.NewBuiltin("get_label_repo_runfiles_path", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var l labelValue
			if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &l); err != nil {
				return nil, err
			}
			return starlark.String(shortPath(l.pkg)), nil
		}),
	}
	for _, name := range []string{"is_tool_configuration", "stamp_binaries", "get_legacy_external_runfiles", "is_bzlmod_enabled"} {
		fields[name] = starlark.NewBuiltin(name, pythonConfig)
	}
	return record("py_internal", fields)
}

var versionedLibrary = regexp.MustCompile(`^.+\.(so|dylib)(\.\d\w*)+$`)

func pythonSharedLibrary(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var f *ruleFile
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &f); err != nil {
		return nil, err
	}
	switch path.Ext(f.name) {
	case ".so", ".dll", ".dylib", ".pyd", ".wasm", ".xll":
		return starlark.True, nil
	}
	return starlark.Bool(versionedLibrary.MatchString(path.Base(f.name))), nil
}

func pythonConfig(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &ctx); err != nil {
		return nil, err
	}
	a := ctx.actions.analyzer
	switch fn.Name() {
	case "stamp_binaries":
		return starlark.False, nil // --nostamp
	case "get_legacy_external_runfiles":
		return starlark.Bool(!strings.HasPrefix(a.bazelVersion, "9.")), nil
	case "is_bzlmod_enabled":
		_, err := a.resolver()
		return starlark.Bool(a.graph.Modules["MODULE.bazel"] != ""), err
	}
	return starlark.Bool(a.isExec()), nil
}

func pythonRunfiles(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	var files *ruleRunfiles
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx, "runfiles", &files); err != nil {
		return nil, err
	}
	result := *files
	if fn.Name() == "make_runfiles_respect_legacy_external_runfiles" {
		result.noLegacy = strings.HasPrefix(ctx.actions.analyzer.bazelVersion, "9.")
	} else {
		result.pythonInits = true
	}
	return &result, nil
}

// Bazel's empty-file supplier runs over the final merged runfiles, including
// files added after the supplier (e.g. the venv's site initialization).
func pythonInitFiles(files []string) []string {
	dirs := make(map[string]bool)
	var explicit []string
	for _, file := range files {
		rel, _ := relativeFile(file, "")
		switch path.Ext(rel) {
		case ".py", ".pyc", ".so":
		default:
			continue
		}
		repo, tail := splitRepository(rel)
		prefix := ""
		if repo != "" {
			prefix = "external/" + repo + "/"
		}
		if base := path.Base(tail); base == "__init__.py" || base == "__init__.pyc" {
			explicit = append(explicit, prefix+path.Dir(tail)+"/__init__.py")
		}
		for dir := path.Dir(tail); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if path.Base(dir) == "__pycache__" {
				continue
			}
			init := prefix + dir + "/__init__.py"
			if dirs[init] {
				break
			}
			dirs[init] = true
		}
	}
	for _, name := range explicit {
		delete(dirs, name)
	}
	return slices.Sorted(maps.Keys(dirs))
}

func pythonRepoMapping(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	var files *ruleRunfiles
	var output *ruleFile
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx, "runfiles", &files, "output", &output); err != nil {
		return nil, err
	}
	s := ctx.actions
	text, err := s.analyzer.repoMapping(s.owner, files)
	if err != nil {
		return nil, err
	}
	act := &action{Text: &textAction{Content: text}}
	return starlark.None, s.register(act, starlark.Tuple{output}, "")
}

// The source side of a repository mapping includes all transitive target
// packages, even dependencies with no runfiles. Share their DAG and omit
// same-repository leaves instead of copying a closure into every target.
type mappingDeps struct {
	repo string
	deps []*mappingDeps
}

func (m *mappingDeps) add(l label, child *mappingDeps) {
	if n := len(m.deps); child != nil && n != 0 && m.deps[n-1] == child {
		return
	}
	if child == nil {
		repo, _ := splitRepository(l.pkg)
		if repo == m.repo {
			return
		}
		if n := len(m.deps); n != 0 && m.deps[n-1].repo == repo {
			return
		}
		child = &mappingDeps{repo: repo}
	}
	m.deps = append(m.deps, child)
}

func (m *mappingDeps) collect(repos map[string]bool, seen map[*mappingDeps]bool) {
	if seen[m] {
		return
	}
	seen[m] = true
	repos[m.repo] = true
	for _, child := range m.deps {
		child.collect(repos, seen)
	}
}

func (a *analyzer) repoMapping(l label, files *ruleRunfiles) (string, error) {
	r, err := a.resolver()
	if err != nil {
		return "", err
	}
	// Python can request the mapping during its own implementation. A
	// files_to_run consumer instead needs the completed producer's scope.
	owner, _ := splitRepository(l.pkg)
	sources := map[string]bool{owner: true}
	scope := &a.mappingScope
	if t, done := a.done[l]; done {
		scope = t.mappingDeps
	}
	if scope != nil {
		scope.collect(sources, make(map[*mappingDeps]bool))
	}
	// Only emit mappings to repositories represented in runfiles paths.
	// Don't force unrelated module extensions to run to enumerate aliases.
	repos := map[string]bool{owner: true}
	for _, link := range files.links.entries {
		// A root symlink can introduce a repository directory even when
		// its target lives elsewhere. Ordinary links are under _main.
		repo := ""
		if link.root {
			repo, _, _ = strings.Cut(link.name, "/")
		}
		repos[repo] = true
	}
	for _, item := range files.files.flatten() {
		file := item.(*ruleFile)
		rel, _ := relativeFile(file.name, a.binPrefix())
		repo, _ := splitRepository(rel)
		repos[repo] = true
		sources[repo] = true
	}
	// A module can import thousands of extension repositories. Only look
	// up names that can match a runfiles destination, including redirects
	// whose replacement may have a completely different canonical name.
	candidates := make(map[string]bool)
	for repo := range repos {
		_, suffix, _ := strings.Cut(repo, r.separator)
		// A module's canonical name can itself end in the separator,
		// and exported names can contain '+'. Check all possible splits.
		for {
			_, short, ok := strings.Cut(suffix, r.separator)
			if !ok {
				break
			}
			candidates[short] = true
			suffix = short
		}
	}
	for _, use := range r.modules[0].uses {
		for name := range use.overrides {
			candidates[name] = true
		}
	}
	type mapping struct{ alias, dest string }
	relevant := make(map[*repoScope][]mapping)
	var out strings.Builder
	// Sort fields before serialization: "support+" precedes
	// "support++ext+repo" even though '+' sorts before ','.
	names := slices.Sorted(maps.Keys(sources))
	for len(names) > 0 {
		from := names[0]
		names = names[1:]
		scope := r.scopes[from]
		if scope == nil {
			continue
		}
		// Bazel 9 merges consecutive siblings with the same mapping.
		// Direct repository rules can share a scope across different
		// prefixes, and a generated name can itself contain '+'.
		source := from
		if r.separator == "+" {
			if last := strings.LastIndexByte(from, '+'); last >= 0 {
				prefix := from[:last+1]
				remaining := len(names)
				for len(names) > 0 && r.scopes[names[0]] == scope &&
					strings.HasPrefix(names[0], prefix) && !strings.Contains(names[0][last+1:], "+") {
					names = names[1:]
				}
				if len(names) != remaining {
					source = prefix + "*"
				}
			}
		}
		rows, cached := relevant[scope]
		if !cached {
			for alias, imp := range scope.entries {
				if alias == "" || imp.ext != nil && !candidates[imp.name] {
					continue
				}
				dest := imp.name
				if imp.ext != nil || imp.rootAlias != "" {
					dest, err = r.resolveName(from, alias, true)
					if err != nil {
						return "", err
					}
				}
				if !repos[dest] {
					continue
				}
				if dest == "" {
					dest = "_main"
				}
				rows = append(rows, mapping{alias, dest})
			}
			slices.SortFunc(rows, func(x, y mapping) int { return cmp.Compare(x.alias, y.alias) })
			relevant[scope] = rows
		}
		for _, row := range rows {
			out.WriteString(source)
			out.WriteByte(',')
			out.WriteString(row.alias)
			out.WriteByte(',')
			out.WriteString(row.dest)
			out.WriteByte('\n')
		}
	}
	return out.String(), nil
}

// Use Bazel 7's non-zip launcher with a local Python 3 interpreter. The
// launcher depends on the template and entry point name; it is the action
// invoking the launcher that depends on the contents of its runfiles.
func (a *analyzer) python(l label, main string, srcs, runtime []string) (target, error) {
	if main == "" {
		main = l.name + ".py"
	}
	entry, err := a.parseLabel(l.pkg, main)
	if err != nil {
		return target{}, err
	}
	rel := path.Join(entry.pkg, entry.name)
	var found bool
	for _, src := range srcs {
		if strings.TrimPrefix(src, a.binPrefix()) == rel {
			found = true
			break
		}
	}
	if !found || !strings.HasSuffix(rel, ".py") {
		return target{}, fmt.Errorf("expected Python main %s in srcs", entry)
	}
	ws, err := a.graph.workspace()
	if err != nil {
		return target{}, err
	}
	const template = "external/bazel_tools/tools/python/python_bootstrap_template.txt"
	if a.pythonInterpreter == "" {
		r, err := a.resolver()
		if err != nil {
			return target{}, err
		}
		if _, err := r.resolve("", "bazel_tools"); err != nil {
			return target{}, err
		}
		a.graph.Sources = append(a.graph.Sources, template)
		a.graph.RepoEnv["FAZEL_PYTHON"] = environmentKey("FAZEL_PYTHON")
		a.pythonInterpreter = os.Getenv("FAZEL_PYTHON")
	}
	python := a.pythonInterpreter
	if !path.IsAbs(python) {
		return target{}, fmt.Errorf("FAZEL_PYTHON must name an absolute Python 3 interpreter")
	}
	out := []string{a.binPrefix() + path.Join(l.pkg, l.name)}
	a.graph.Actions = append(a.graph.Actions, action{
		Inputs: []string{template}, Outputs: out,
		Text: &textAction{Substitutions: [][2]string{
			{"%shebang%", "#!" + python}, {"%python_binary%", python},
			{"%workspace_name%", ws}, {"%main%", path.Join(ws, shortPath(rel))},
			{"%imports%", ""}, {"%coverage_tool%", ""},
			{"%is_zipfile%", "False"}, {"%import_all%", "True"},
		}},
	})
	return target{files: out, programs: out, runfiles: unique(append(runtime, srcs...))}, nil
}

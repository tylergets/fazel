package build

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

func (opts Options) binPrefix() string {
	return "bazel-out/k8-" + opts.Mode + "/bin/"
}

type action struct {
	Inputs, Outputs []string
	headers         *compileHeaders // shared across translation units; encoded by graphRecord
	Command         string          `json:",omitempty"`
	Script          string          `json:",omitempty"`
	Args            []string        `json:",omitempty"`
	Depfile         string          `json:",omitempty"`
	Text            *textAction     `json:",omitempty"`
	Run             *runAction      `json:",omitempty"`
}

type graph struct {
	Workspace    string            `json:",omitempty"`
	Repositories repositories      `json:",omitempty"`
	RepoEnv      map[string]string `json:",omitempty"`
	Registry     map[string]string `json:",omitempty"`
	Packages     map[string]string // empty digest means a checked non-package directory
	Modules      map[string]string
	Globs        []globRecord
	Sources      []string
	Actions      []action // topological order
	Programs     []string
	Runfiles     map[string][]string `json:",omitempty"`
}

type packageFile struct {
	conditions   map[string]bool
	loading      bool
	name, digest string
	data         []byte
	rules        map[string]*rule
}

type target struct {
	toolchain starlark.Value
	files     []string
	programs  []string
	runfiles  []string
	cc        *ccInfo
	producers map[string]*action
}

// Starlark rules can define separate actions for default and optional
// outputs. Walk only the requested producers, once per action.
func (a *analyzer) materialize(t target) {
	if t.cc != nil {
		a.graph.Actions = append(a.graph.Actions, t.cc.outputs...)
		t.cc.outputs = nil
	}
	if t.producers != nil {
		a.materializeFiles(t.producers, t.files)
	}
}

func (a *analyzer) materializeFiles(producers map[string]*action, files []string) {
	for _, name := range files {
		if act := producers[name]; act != nil {
			for _, out := range act.Outputs {
				delete(producers, out)
			}
			a.materializeFiles(producers, act.Inputs)
			a.graph.Actions = append(a.graph.Actions, *act)
		}
	}
}

type analyzer struct {
	pythonInterpreter string
	cacheDir          string
	repos             *resolver
	files             map[string]*packageFile
	listings          map[string][]fs.DirEntry
	modules           map[string]*starlark.Program
	done              map[label]target
	active            map[label]bool
	graph             graph
	opts              Options
}

func (a *analyzer) lookup(pkg string) (*packageFile, error) {
	if f := a.files[pkg]; f != nil {
		return f, nil
	}
	f := new(packageFile)
	for _, base := range []string{"BUILD.bazel", "BUILD"} {
		filename := path.Join(pkg, base)
		data, err := a.graph.Repositories.readFile(filename)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		f.name, f.data, f.digest = filename, data, cache.Digest(data)
		break
	}
	a.files[pkg] = f
	return f, nil
}

func (a *analyzer) matches(g graph) bool {
	if _, legacy := g.Modules["WORKSPACE"]; legacy {
		if _, err := os.Stat("WORKSPACE.bazel"); !os.IsNotExist(err) {
			return false
		}
	}
	if g.Repositories != nil {
		if len(g.Registry) != 0 {
			_, builtin := g.Modules["external/bazel_tools/MODULE.bazel"]
			if builtin != (os.Getenv("FAZEL_BAZEL_TOOLS") != "") {
				return false
			}
		}
		for name, digest := range g.Registry {
			data, err := registryFile(name)
			if err != nil || cache.Digest(data) != digest {
				return false
			}
		}
		for _, repo := range g.Repositories {
			if repo.Archive != nil {
				if err := repo.materializeArchive(a.cacheDir); err != nil {
					return false
				}
			}
		}
		// Check the old mappings independently. A changed override must not
		// leave cached package contents behind for the subsequent analysis.
		a = &analyzer{graph: g, files: make(map[string]*packageFile)}
		for key, digest := range g.RepoEnv {
			if environmentKey(key) != digest {
				return false
			}
		}
	}
	if g.Workspace != "" {
		name, err := workspaceName()
		if err != nil || name != g.Workspace {
			return false
		}
	}
	for pkg, digest := range g.Packages {
		f, err := a.lookup(pkg)
		if err != nil || f.digest != digest {
			return false
		}
	}
	for name, digest := range g.Modules {
		src, err := g.Repositories.readFile(name)
		if err != nil || cache.Digest(src) != digest {
			return false
		}
	}
	for _, pattern := range g.Globs {
		matches, err := a.glob(pattern)
		if err != nil || cache.Key("glob", matches) != pattern.Digest {
			return false
		}
	}
	return true
}

func workspaceOutput(name string) bool {
	return name == ".git" || name == "fazel-bin" || strings.HasPrefix(name, "bazel-")
}

func (a *analyzer) roots(targets []string) ([]label, error) {
	var roots []label
	for _, text := range targets {
		if prefix, ok := strings.CutSuffix(text, "/..."); ok && strings.HasPrefix(text, "//") {
			base := strings.TrimPrefix(prefix, "//")
			if text == "//..." {
				base = ""
			}
			if base != "" && !validPath(base) {
				return nil, fmt.Errorf("invalid target pattern %q", text)
			}
			if base == "" {
				base = "."
			}
			err := fs.WalkDir(os.DirFS("."), base, func(name string, d fs.DirEntry, err error) error {
				if err != nil || !d.IsDir() {
					return err
				}
				if workspaceOutput(d.Name()) {
					return fs.SkipDir
				}
				if name == "." {
					name = ""
				}
				f, err := a.lookup(name)
				if err != nil {
					return err
				}
				if f.name != "" {
					roots = append(roots, label{name, "all"})
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			continue
		}
		if prefix, ok := strings.CutSuffix(text, ":*"); ok {
			text = prefix + ":all"
		}
		l, err := a.parseLabel("", text)
		if err != nil {
			return nil, err
		}
		roots = append(roots, l)
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no matching packages")
	}
	return roots, nil
}

func analyze(targets []string, store cache.Store, stats *Stats, opts Options) (graph, error) {
	a := analyzer{
		cacheDir: store.Dir,
		files:    make(map[string]*packageFile), done: make(map[label]target), active: make(map[label]bool), opts: opts,
		graph: graph{Packages: make(map[string]string), Modules: make(map[string]string)},
	}
	roots, err := a.roots(targets)
	if err != nil {
		return graph{}, err
	}
	keyParts := []string{"graph-v14", opts.Mode, opts.Command, os.Getenv("FAZEL_SCRIPT_SHELL")}
	if len(opts.Cxxopts) > 0 {
		keyParts = append(keyParts, cache.Key("cxxopt", opts.Cxxopts))
	}
	for _, l := range roots {
		f, err := a.lookup(l.pkg)
		if err != nil {
			return graph{}, err
		}
		keyParts = append(keyParts, l.String(), f.digest)
	}
	key := cache.Key("analysis", keyParts)
	if data, ok := store.Get(key); ok {
		if hit, ok := decodeGraph(data); ok && a.matches(hit) {
			stats.AnalysisHit = true
			return hit, nil
		}
	}
	for _, root := range roots {
		f, err := a.load(root.pkg)
		if err != nil {
			return graph{}, err
		}
		names := []string{root.name}
		if root.name == "all" && f.rules["all"] == nil {
			names = nil
			for name, r := range f.rules {
				if name != r.name || r.kind == "source" || r.kind == "toolchain" || slices.Contains(r.tags, "manual") {
					continue
				}
				if opts.Command == "test" && !r.isTest() {
					continue
				}
				names = append(names, name)
			}
			slices.Sort(names)
		}
		for _, name := range names {
			l := label{root.pkg, name}
			t, err := a.resolve(l, root.pkg)
			if err != nil {
				return graph{}, fmt.Errorf("%s: %w", l, err)
			}
			a.materialize(t)
			if opts.Command == "test" && (f.rules[name] == nil || !f.rules[name].isTest()) {
				continue
			}
			a.graph.Programs = append(a.graph.Programs, t.programs...)
		}
	}
	a.graph.Programs = unique(a.graph.Programs)
	if opts.Command == "run" && len(a.graph.Programs) != 1 {
		return graph{}, fmt.Errorf("run requires one executable")
	}
	for _, f := range a.files {
		if f.rules != nil {
			stats.BuildEvaluations++
		}
	}
	data, err := encodeGraph(a.graph)
	if err != nil {
		return graph{}, err
	}
	store.Put(key, data)
	return a.graph, nil
}

func (a *analyzer) load(pkg string) (*packageFile, error) {
	f, err := a.lookup(pkg)
	if err != nil {
		return nil, err
	}
	if f.name == "" {
		return nil, fmt.Errorf("no BUILD file for //%s", pkg)
	}
	if f.rules == nil {
		if f.loading {
			return nil, fmt.Errorf("package configuration cycle at //%s", pkg)
		}
		f.loading = true
		f.rules, f.conditions, err = a.evaluate(pkg, f.name, f.data)
		f.loading = false
		if err != nil {
			return nil, err
		}
		a.graph.Packages[pkg] = f.digest
	}
	return f, nil
}

func (a *analyzer) checkBoundary(l label) error {
	for dir := path.Dir(l.name); dir != "."; dir = path.Dir(dir) {
		pkg := path.Join(l.pkg, dir)
		f, err := a.lookup(pkg)
		if err != nil {
			return err
		}
		if f.name != "" {
			return fmt.Errorf("%s crosses package boundary //%s", l, pkg)
		}
		a.graph.Packages[pkg] = ""
	}
	return nil
}

func unique(files []string) []string {
	if len(files) < 2 {
		return files
	}
	seen := make(map[string]bool, len(files))
	out := files[:0]
	for _, name := range files {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func (a *analyzer) resolve(l label, from string) (target, error) {
	f, err := a.load(l.pkg)
	if err != nil {
		return target{}, err
	}
	r := f.rules[l.name]
	if from != l.pkg && (r == nil || !r.visible(l.pkg, from)) {
		return target{}, fmt.Errorf("%s is not visible to //%s", l, from)
	}
	if r != nil && r.name != l.name {
		owner, err := a.resolve(label{l.pkg, r.name}, from)
		if err != nil {
			return target{}, err
		}
		return target{files: []string{a.opts.binPrefix() + path.Join(l.pkg, l.name)}, producers: owner.producers}, nil
	}
	if t, ok := a.done[l]; ok {
		return t, nil
	}
	if a.active[l] {
		return target{}, fmt.Errorf("dependency cycle at %s", l)
	}
	a.active[l] = true
	defer delete(a.active, l)
	var t target
	if r == nil || r.kind == "source" {
		if err := a.checkBoundary(l); err != nil {
			return target{}, err
		}
		src := path.Join(l.pkg, l.name)
		if strings.HasPrefix(src, "bazel-out/") {
			return target{}, fmt.Errorf("reserved source path %s", src)
		}
		a.graph.Sources = append(a.graph.Sources, src)
		t.files = []string{src}
	} else {
		t, err = a.resolveRule(l, r)
		if err != nil {
			return target{}, fmt.Errorf("%s: %w", l, err)
		}
		if a.opts.Command != "build" && len(t.programs) == 1 && r.kind != "alias" && r.kind != "test_suite" {
			if a.graph.Runfiles == nil {
				a.graph.Runfiles = make(map[string][]string)
			}
			a.graph.Runfiles[t.programs[0]] = unique(append(t.runfiles, t.programs[0]))
		}
	}
	a.done[l] = t
	return t, nil
}

func (a *analyzer) resolveRule(l label, r *rule) (target, error) {
	if r.custom != nil {
		return a.resolveCustom(l, r)
	}
	binPrefix := a.opts.binPrefix()
	locations := make(map[label][]string)
	get := func(labels []string, runtime bool) ([]string, error) {
		var files []string
		for _, text := range labels {
			dep, err := a.parseLabel(l.pkg, text)
			if err != nil {
				return nil, err
			}
			t, err := a.resolve(dep, l.pkg)
			if err != nil {
				return nil, err
			}
			a.materialize(t)
			locations[dep] = t.files
			files = append(files, t.files...)
			if runtime {
				files = append(files, t.runfiles...)
			}
		}
		return unique(files), nil
	}
	if r.kind == "alias" || r.kind == "toolchain" {
		dep, err := a.parseLabel(l.pkg, r.actual)
		if err != nil {
			return target{}, err
		}
		return a.resolve(dep, l.pkg)
	}
	if r.kind == "test_suite" {
		var t target
		if len(r.tests) == 0 {
			for name, child := range a.files[l.pkg].rules {
				if child.name == name && strings.HasSuffix(child.kind, "_test") && !slices.Contains(child.tags, "manual") {
					r.tests = append(r.tests, name)
				}
			}
			slices.Sort(r.tests)
		}
		for _, text := range r.tests {
			test, err := a.parseLabel(l.pkg, text)
			if err != nil {
				return target{}, err
			}
			child, err := a.resolve(test, l.pkg)
			if err != nil {
				return target{}, err
			}
			t.programs = append(t.programs, child.programs...)
		}
		return t, nil
	}
	srcs, err := get(r.srcs, false)
	if err != nil {
		return target{}, err
	}
	runtimeFiles, err := get(append(r.data, r.runtimeDeps...), true)
	if err != nil {
		return target{}, err
	}
	switch r.kind {
	case "filegroup", "sh_library", "py_library":
		return target{files: srcs, runfiles: runtimeFiles}, nil
	case "py_binary", "py_test":
		return a.python(l, r.main, srcs, runtimeFiles)
	case "sh_binary", "sh_test":
		if len(srcs) != 1 {
			return target{}, fmt.Errorf("expected one script")
		}
		out := binPrefix + path.Join(l.pkg, l.name)
		a.graph.Actions = append(a.graph.Actions, action{Inputs: srcs, Outputs: []string{out}, Args: []string{"cp", srcs[0], out}})
		return target{files: []string{out}, programs: []string{out}, runfiles: unique(append(runtimeFiles, srcs...))}, nil
	case "cc_binary", "cc_library", "cc_test":
		hdrs, err := get(append(r.cc.hdrs, r.cc.textual...), false)
		if err != nil {
			return target{}, err
		}
		return a.compile(l, r, srcs, hdrs, runtimeFiles)
	}
	tools, err := get(r.tools, false)
	if err != nil {
		return target{}, err
	}
	var t target
	outputLocations := strings.Contains(r.cmd, "$(location") || strings.Contains(r.cmd, "$(execpath") ||
		strings.Contains(r.cmd, "$(rootpath") || strings.Contains(r.cmd, "$(rlocationpath")
	for _, name := range r.outs {
		if err := a.checkBoundary(label{l.pkg, name}); err != nil {
			return target{}, err
		}
		out := binPrefix + path.Join(l.pkg, name)
		t.files = append(t.files, out)
		if outputLocations {
			locations[label{l.pkg, name}] = []string{out}
		}
	}
	cmd, err := a.expand(r.cmd, l.pkg, binPrefix, t.files, srcs, locations)
	if err != nil {
		return target{}, err
	}
	act := action{Inputs: unique(append(srcs, tools...)), Outputs: t.files, Command: cmd}
	// Bazel's Linux CommandHelper counts the setup prefix toward its 64k
	// threshold. The generated script is itself a cached build product.
	const setup = "source " + genruleSetup + "; "
	if len(setup)+len(cmd) > 64000 {
		shell := os.Getenv("FAZEL_SCRIPT_SHELL")
		if shell == "" {
			shell = "/bin/bash"
		}
		act.Script = binPrefix + path.Join(l.pkg, l.name+".genrule_script.sh")
		act.Command = ""
		act.Inputs = append(act.Inputs, act.Script)
		a.graph.Actions = append(a.graph.Actions, action{
			Outputs: []string{act.Script},
			Text:    &textAction{Content: "#!" + shell + "\n" + setup + cmd},
		})
	}
	a.graph.Actions = append(a.graph.Actions, act)
	if r.executable {
		t.programs = t.files
	}
	return t, nil
}

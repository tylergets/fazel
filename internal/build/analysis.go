package build

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

func (opts Options) binPrefix() string {
	return "bazel-out/k8-" + opts.Mode + "/bin/"
}

// Bazel 7.6's default host platform resolves to different canonical labels
// in WORKSPACE and Bzlmod. The mnemonic also enters GCC's -frandom-seed.
var (
	legacyExec = executionBin(platformsOption, "@@internal_platforms_do_not_use//host:host")
	moduleExec = executionBin(platformsOption, "@@platforms//host:host")
)

func executionBin(key, platform string) string {
	// OutputPathMnemonicComputer hashes length-prefixed option differences
	// from the exec baseline. Mode and CPU are already in the directory name.
	option := key + "=[" + platform + "]"
	encoded := binary.AppendUvarint(nil, uint64(len(option)))
	return "bazel-out/k8-opt-exec-ST-" + cache.Digest(append(encoded, option...))[:12] + "/bin/"
}

func (a *analyzer) binPrefix() string {
	if a.prefix != "" {
		return a.prefix
	}
	if a == a.exec {
		return a.graph.ExecPrefix
	}
	return a.opts.binPrefix()
}

// File.short_path, rootpath and runfiles strip the producing configuration,
// which may differ from the consumer's after a transition.
func relativeFile(file, prefix string) (string, bool) {
	if isStatusFile(file) {
		return path.Base(file), true
	}
	if rel, ok := strings.CutPrefix(file, prefix); prefix != "" && ok {
		return rel, true
	}
	if !strings.HasPrefix(file, "bazel-out/") {
		return file, false
	}
	dir, rel, ok := strings.Cut(strings.TrimPrefix(file, "bazel-out/"), "/bin/")
	if ok && validRepo(dir) {
		return rel, true
	}
	return file, false
}

type action struct {
	Inputs, Outputs []string
	headers         *compileHeaders // shared across translation units; encoded by graphRecord
	Command         string          `json:",omitempty"`
	Script          string          `json:",omitempty"`
	Link            linkKind        `json:",omitempty"`
	LinkTarget      string          `json:",omitempty"` // normalized target_path, never dereferenced
	Directory       bool            `json:",omitempty"` // single tree output
	Trees           []string        `json:",omitempty"` // tree paths in a multi-output action
	NoCache         bool            `json:",omitempty"`
	NoRemote        bool            `json:",omitempty"`
	NoSandbox       bool            `json:",omitempty"`
	emitted         bool            // only on deferred actions during analysis
	mnemonic        string          // action sharing during analysis, not part of the execution key
	Args            []string        `json:",omitempty"`
	Depfile         string          `json:",omitempty"`
	Text            *textAction     `json:",omitempty"`
	Run             *runAction      `json:",omitempty"`
}

func (a *action) isTree(name string) bool {
	return a.Directory || slices.Contains(a.Trees, name)
}

type graph struct {
	WorkspaceStatus   bool                `json:",omitempty"`
	Mirrors           map[string]string   `json:",omitempty"` // additional published paths for shared outputs
	ExecPrefix        string              `json:",omitempty"`
	TargetPrefix      string              `json:",omitempty"` // common top-level configuration after rule transitions
	Workspace         string              `json:",omitempty"`
	Repositories      repositories        // an empty map still requires module and environment validation
	RepoLinks         map[string]string   `json:",omitempty"` // output -> canonical external repository
	RepoEnv           map[string]string   `json:",omitempty"`
	RepoTools         map[string]string   `json:",omitempty"`
	RepoWhich         map[string]string   `json:",omitempty"`
	CCTools           map[string]string   `json:",omitempty"` // action tool name -> selected absolute path
	RepoPaths         repoPaths           `json:",omitempty"`
	IgnoredDirs       map[string][]string `json:",omitempty"` // REPO.bazel patterns by canonical repository
	MissingFiles      map[string]bool     `json:",omitempty"`
	Registry          map[string]string   `json:",omitempty"`
	ToolchainPackages map[string][]string `json:",omitempty"`
	Metadata          map[string]string   `json:",omitempty"`
	ExtensionFacts    factInputs          `json:",omitempty"`
	Packages          map[string]string   // empty digest means a checked non-package directory
	Modules           map[string]string
	Globs             []globRecord
	Sources           []string
	Actions           []action          // topological order
	Messages          map[string]string `json:",omitempty"` // primary output -> progress text, outside action keys
	Programs          []string
	RunSiblings       []string                   `json:",omitempty"`
	ProgramArgs       map[string][]string        `json:",omitempty"`
	ProgramEnv        map[string][]string        `json:",omitempty"`
	ProgramShards     map[string]int             `json:",omitempty"`
	Runfiles          map[string]runfileManifest `json:",omitempty"`
}

type packageFile struct {
	features     featureRequests
	conditions   map[string]configCondition
	loading      bool
	name, digest string
	data         []byte
	rules        map[string]*rule
	toolchains   *registrationIndex
}

type target struct {
	cfg                 *analyzer // after incoming transitions; nil for file targets
	generator           *analyzer // configured owner of a generated file
	actual              *label    // final label behind an alias, in the selected configuration
	mappingDeps         *mappingDeps
	class               string
	providers           starlark.StringDict
	defaults            *fileSet
	files               []string
	programs            []string
	runfiles            []string
	shadowed            []string
	links               runfileLinks
	defaultSet, dataSet *ruleRunfiles
	cc                  *ccInfo
	java                *javaInfo
	proto               *protoInfo
}

func (t target) manifest() runfileManifest {
	m := runfileManifest{Files: t.runfiles, Roots: t.links.paths, shadowed: t.shadowed}
	if t.defaultSet != nil {
		m.PythonInits, m.NoLegacy = t.defaultSet.pythonInits, t.defaultSet.noLegacy
	}
	return m
}

// Starlark rules can define separate actions for default and optional
// outputs. Walk only the requested producers, once per action.
func (a *analyzer) materialize(t target) []string {
	if t.defaults != nil {
		t.files = t.defaults.appendNames(nil)
	}
	if len(a.producers) != 0 || t.defaults != nil {
		a.materializeFiles(t.files)
		if len(t.programs) != 0 {
			a.materializeFiles(t.programs)
			a.materializeFiles(t.manifest().inputs())
		}
	}
	return t.files
}

func (a *analyzer) materializeFiles(files []string) {
	for _, name := range files {
		if isStatusFile(name) {
			a.graph.WorkspaceStatus = true
			continue
		}
		if act := a.producers[name]; act != nil && !act.emitted {
			act.emitted = true
			if act.LinkTarget != "" {
				if repo := linkedRepository(name, act.LinkTarget); repo != "" {
					if a.graph.RepoLinks == nil {
						a.graph.RepoLinks = map[string]string{}
					}
					a.graph.RepoLinks[name] = repo
				}
			}
			a.materializeFiles(act.Inputs)
			if h := act.headers; h != nil && !h.emitted {
				h.emitted = true
				a.materializeFiles(h.names)
			}
			a.graph.Actions = append(a.graph.Actions, *act)
		}
	}
}

// All configurations write to one topologically ordered graph and share
// unconfigured repository, directory and compiled Starlark state.
type analysisState struct {
	repositoryCache
	bazelVersion      string
	platformJava      *javaToolchain
	pythonInterpreter string
	repos             *resolver
	listings          map[string][]fs.DirEntry
	globResults       map[string]stringList
	generatedHubs     map[string][]string // recursive registration roots, shared across configurations
	ignored           map[string]bool
	modules           map[string]*starlark.Program
	buildModules      *loader           // frozen BUILD imports shared by packages and configurations
	modulePkgs        map[string]string // defining packages, including for analysis-time calls
	repoMetadata      map[string]labelList
	repoScratch       []string          // private directories referenced by later repository rules
	watched           map[string]string // root extension inputs, including absent files
	downloadFailed    bool
	producers         map[string]*action   // deferred outputs, including files passed through providers
	treeFiles         map[string]*ruleFile // preserve the declaring owner through native filegroups
	manifests         map[string]*ruleFile // shared by aliases and repeated FilesToRunProvider reads
	mappingScope      mappingDeps          // configured dependencies of the rule currently being analyzed
	graph             graph
	base              *analyzer
	none              *analyzer
	exec              *analyzer
	evaluations       int
}

type analyzer struct {
	*analysisState
	files      map[string]*packageFile
	done       map[label]target
	active     map[label]bool
	aspects    map[aspectKey]*aspectResult
	selected   map[label]*resolvedToolchain
	opts       Options
	settings   starlark.StringDict
	platform   map[label]label // constraint setting -> value; nil for the default host
	vars       *starlark.Dict
	config     starlark.Value
	java       *javaToolchain
	runner     *javaInfo
	protobuf   *protoToolchain
	prefix     string
	toolConfig bool
	execTarget *analyzer
	configs    map[string]*analyzer // variants indexed separately on base and exec
}

func newAnalyzer(state *analysisState, opts Options) *analyzer {
	a := &analyzer{analysisState: state, opts: opts, files: make(map[string]*packageFile),
		done: make(map[label]target), active: make(map[label]bool)}
	if state.base == nil {
		state.base = a
	}
	return a
}

func (a *analyzer) execPrefix() (string, error) {
	if strings.HasPrefix(a.bazelVersion, "9.") {
		return "bazel-out/k8-opt-exec/bin/", nil
	}
	if _, err := os.Stat("MODULE.bazel"); err == nil {
		return moduleExec, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return legacyExec, nil
}

func (a *analyzer) isExec() bool {
	return a.toolConfig
}

// An exec edge resets native target options (including a mode changed by
// a tool's own transition), but carries Starlark settings to nested tools.
// Memoize the result per incoming configuration, not per dependency.
func (a *analyzer) execution() (*analyzer, error) {
	if a.execTarget != nil {
		return a.execTarget, nil
	}
	if a.exec == nil {
		prefix, err := a.execPrefix()
		if err != nil {
			return nil, err
		}
		a.graph.ExecPrefix = prefix
		a.exec = newAnalyzer(a.analysisState, Options{Mode: "opt", Command: "build"})
		a.exec.toolConfig = true
		a.exec.execTarget = a.exec
	}
	var forwarded starlark.StringDict
	for k, value := range a.settings {
		// Bazel 9 retains an explicit host priority in the fingerprint.
		keepHost := k == extraPlatformsOption && strings.HasPrefix(a.bazelVersion, "9.")
		if !keepHost && strings.HasPrefix(k, "//command_line_option:") {
			continue
		}
		if forwarded == nil {
			forwarded = starlark.StringDict{}
		}
		forwarded[k] = value
	}
	var err error
	a.execTarget, err = a.exec.configured(forwarded)
	return a.execTarget, err
}

func (a *analyzer) lookup(pkg string) (*packageFile, error) {
	if f := a.files[pkg]; f != nil {
		return f, nil
	}
	if a != a.base {
		// BUILD bytes and package boundaries are independent of select().
		// Only the evaluated rules and conditions belong to this variant.
		base, err := a.base.lookup(pkg)
		if err != nil {
			return nil, err
		}
		f := &packageFile{name: base.name, data: base.data, digest: base.digest}
		a.files[pkg] = f
		return f, nil
	}
	if err := a.loadRepoDefaults(pkg); err != nil {
		return nil, err
	}
	if a.ignoredPackage(pkg) {
		return &packageFile{}, nil
	}
	f, err := a.readPackage(pkg)
	if err == nil {
		a.files[pkg] = f
	}
	return f, err
}

func (a *analyzer) readPackage(pkg string) (*packageFile, error) {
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
	return f, nil
}

// Large module graphs can have hundreds of registry entries and .bzl files.
// Validate independent reads concurrently, retaining the serial path for
// small workspaces and stopping at the first changed or missing input.
func (a *analyzer) matchDigests(files map[string]string, read func(string) ([]byte, error), externalOnly bool) bool {
	match := func(name, digest string) bool {
		src, err := read(name)
		return err == nil && cache.Digest(src) == digest
	}
	var batch []string
	jobs := min(a.opts.Jobs, 8)
	if jobs > 1 && len(files) >= 32 {
		batch = make([]string, 0, len(files))
	}
	for name, digest := range files {
		if externalOnly && !strings.HasPrefix(name, "external/") {
			continue
		}
		if batch != nil {
			batch = append(batch, name)
		} else if !match(name, digest) {
			return false
		}
	}
	if len(batch) == 0 {
		return true
	}
	return parallelInputs(len(batch), jobs, func(i int) error {
		name := batch[i]
		if !match(name, files[name]) {
			return fs.ErrInvalid
		}
		return nil
	}) == nil
}

func (a *analyzer) matches(g graph, observed map[string]string) bool {
	if g.ExecPrefix != "" {
		if prefix, err := a.execPrefix(); err != nil || prefix != g.ExecPrefix {
			return false
		}
	}
	if _, legacy := g.Modules["WORKSPACE"]; legacy {
		if _, err := os.Stat("WORKSPACE.bazel"); !os.IsNotExist(err) {
			return false
		}
	}
	// ctx.configuration.default_shell_env can read the tool path even
	// when no external repository was needed.
	for key, digest := range g.RepoEnv {
		if environmentKey(key) != digest {
			return false
		}
	}
	// A local toolchain can be selected even without an external repository.
	for name, want := range g.RepoWhich {
		_, got, err := findRepoTool(repositoryToolPath(g.RepoEnv), name, a.store.Dir)
		if err != nil || got != want {
			return false
		}
	}
	if g.Repositories != nil {
		// Check local declarations and patches before reconstructing any
		// archived repository that may run the root's patch commands.
		for name, digest := range g.Modules {
			if !strings.HasPrefix(name, "external/") {
				if got, ok := observed[name]; ok {
					if got != digest {
						return false
					}
					continue
				}
				if src, err := os.ReadFile(name); err != nil || cache.Digest(src) != digest {
					return false
				}
			}
		}
		if !g.RepoPaths.valid() {
			return false
		}
		if len(g.Registry) != 0 {
			_, builtin := g.Modules["external/bazel_tools/MODULE.bazel"]
			if builtin != (bazelToolsRoot() != "") {
				return false
			}
		}
		if !a.matchDigests(g.Registry, registryFile, false) {
			return false
		}
		if !a.matchMetadata(g.Metadata) {
			return false
		}
		if err := g.Repositories.restore(a.repositoryCache); err != nil {
			return false
		}
		for name, digest := range g.RepoTools {
			if got, err := g.Repositories.toolDigest(name, a.store.Dir); err != nil || got != digest {
				return false
			}
		}
		// Check the old mappings independently. A changed override must not
		// leave cached package contents behind for the subsequent analysis.
		check := newAnalyzer(&analysisState{graph: g, ignored: a.ignored, repositoryCache: a.repositoryCache}, a.opts)
		// Analysis already read the requested BUILD files for the graph key.
		// A cached repository mapping can only change external paths.
		for pkg, f := range a.files {
			if !strings.HasPrefix(pkg, "external/") {
				check.files[pkg] = f
			}
		}
		a = check
	}
	for name := range g.MissingFiles {
		if _, err := os.Stat(g.Repositories.sourcePath(name)); !os.IsNotExist(err) {
			return false
		}
	}
	if g.Workspace != "" {
		name, err := workspaceName()
		if err != nil || name != g.Workspace {
			return false
		}
	}
	a.prefetchGlobDirs(g)
	for base, want := range g.ToolchainPackages {
		if got, err := a.discover(base); err != nil || !slices.Equal(got, want) {
			return false
		}
	}
	for pkg, digest := range g.Packages {
		f, err := a.lookup(pkg)
		if err != nil || f.digest != digest {
			return false
		}
	}
	if !a.matchDigests(g.Modules, g.Repositories.readFile, g.Repositories != nil) {
		return false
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
	return name == ".git" || name == "fazel-bin" || name == "fazel-out" || strings.HasPrefix(name, "bazel-")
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
			packages, err := a.discover(base)
			if err != nil {
				return nil, err
			}
			for _, name := range packages {
				roots = append(roots, label{name, "all"})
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
	version := os.Getenv("USE_BAZEL_VERSION")
	if !strings.HasPrefix(version, "9.") {
		version = "7.6.0"
	}
	a := newAnalyzer(&analysisState{
		bazelVersion:    version,
		repoMetadata:    make(map[string]labelList),
		repositoryCache: repositoryCache{store: store, jobs: opts.Jobs, offline: opts.DisableDownloads, progress: opts.Progress},
		graph:           graph{Packages: make(map[string]string), Modules: make(map[string]string), RepoEnv: make(map[string]string)},
	}, opts)
	defer func() {
		for _, dir := range a.repoScratch {
			removeRepoScratch(dir)
		}
	}()
	ignoreDigest, err := a.readIgnore()
	if err != nil {
		return graph{}, err
	}
	roots, err := a.roots(targets)
	if err != nil {
		return graph{}, err
	}
	keyParts := []string{"graph-v164", runtime.GOOS, runtime.GOARCH, version, opts.Mode, opts.Command, os.Getenv("FAZEL_SCRIPT_SHELL"), ignoreDigest}
	// Worktrees often build identical labels with different SDK versions.
	// Keep their analysis records side by side rather than overwriting the
	// last graph whenever a checkout changes the root module.
	if data, err := os.ReadFile("MODULE.bazel"); err == nil {
		keyParts = append(keyParts, cache.Digest(data))
	} else if !os.IsNotExist(err) {
		return graph{}, err
	}
	if len(opts.Cxxopts) > 0 {
		keyParts = append(keyParts, cache.Key("cxxopt", opts.Cxxopts))
	}
	if opts.ShellExecutable != "" {
		keyParts = append(keyParts, "shell_executable", opts.ShellExecutable)
	}
	if opts.features != (featureRequests{}) {
		keyParts = append(keyParts, cache.Key("cc-features", [2]ccFeatures{opts.features.enabled, opts.features.disabled}))
	}
	for _, l := range roots {
		f, err := a.lookup(l.pkg)
		if err != nil {
			return graph{}, err
		}
		keyParts = append(keyParts, l.String(), f.digest)
	}
	key := cache.Key("analysis", keyParts)
	var lookup graphLookup
	if hit, ok := a.cachedGraph(store, key, &lookup); ok {
		stats.AnalysisHit = true
		return hit, nil
	}
	if opts.Progress != nil {
		opts.Progress.Phase("Analyzing targets", len(roots))
	}
	var requested []string
	var top *analyzer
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
			if t.cfg != nil && t.cfg != a.none {
				if top == nil {
					top = t.cfg
				} else if top != t.cfg {
					top = a
				}
			}
			files := a.materialize(t)
			if opts.Command == "run" && len(t.programs) == 1 {
				// A launcher can locate the rule's other default outputs
				// relative to $0, independently of its runfiles manifest.
				program := t.programs[0]
				parent := path.Dir(program) + "/"
				for _, file := range files {
					if rel, ok := strings.CutPrefix(file, parent); ok && file != program {
						sibling, _, _ := strings.Cut(rel, "/")
						a.graph.RunSiblings = append(a.graph.RunSiblings, sibling)
					}
				}
				a.graph.RunSiblings = unique(a.graph.RunSiblings)
			}
			if len(a.graph.Repositories) != 0 {
				requested = append(requested, files...)
			}
			if opts.Command == "test" && (f.rules[name] == nil || !f.rules[name].isTest()) {
				continue
			}
			a.graph.Programs = append(a.graph.Programs, t.programs...)
		}
		if opts.Progress != nil {
			opts.Progress.Advance()
		}
	}
	a.graph.Programs = unique(a.graph.Programs)
	if top != nil && top != a {
		a.graph.TargetPrefix = top.binPrefix()
	}
	if opts.Command == "run" && len(a.graph.Programs) != 1 {
		return graph{}, fmt.Errorf("run requires one executable")
	}
	if a.exec != nil || a.none != nil || len(a.configs) > 1 {
		a.graph.Sources = unique(a.graph.Sources)
	}
	a.graph.trimArchiveInputs(requested)
	if err := a.bindCCTools(); err != nil {
		return graph{}, err
	}
	if err := a.graph.finishRepositories(a.repositoryCache, requested); err != nil {
		return graph{}, err
	}
	stats.BuildEvaluations = a.evaluations
	if a.downloadFailed {
		return a.graph, nil
	}
	if opts.Progress != nil {
		opts.Progress.Phase("Saving analysis", 0)
	}
	data, err := encodeGraph(a.graph, opts.Jobs)
	if err != nil {
		return graph{}, err
	}
	a.saveGraph(store, key, data, &lookup)
	return a.graph, nil
}

// Rules can declare tools they never use, like rules_cc's coverage script
// on an uninstrumented test. Keep only consumed members of pinned archives
// so finishRepositories can omit the entire archive from fresh workers.
func (g *graph) trimArchiveInputs(requested []string) {
	if len(g.Repositories) == 0 {
		return
	}
	var unused map[string]bool
	for _, name := range g.Sources {
		repo, _ := splitRepository(name)
		if r := g.Repositories[repo]; r != nil && r.Archive.pinned() {
			if unused == nil {
				unused = make(map[string]bool)
			}
			unused[name] = true
		}
	}
	if len(unused) == 0 {
		return
	}
	keep := func(names []string) {
		for _, name := range names {
			delete(unused, name)
		}
	}
	keep(requested)
	keep(g.Programs)
	for _, files := range g.Runfiles {
		keep(files.inputs())
	}
	headers := make(map[*compileHeaders]bool)
	for i := range g.Actions {
		act := &g.Actions[i]
		keep(act.Inputs)
		if act.headers != nil && !headers[act.headers] {
			keep(act.headers.names)
			headers[act.headers] = true
		}
	}
	g.Sources = slices.DeleteFunc(g.Sources, func(name string) bool { return unused[name] })
}

func (a *analyzer) load(pkg string) (*packageFile, error) {
	// A Label passed directly through Starlark may not yet have needed
	// its repository. Resolve it when loading a package for analysis.
	if repo, _ := splitRepository(pkg); repo != "" && a.graph.Repositories[repo] == nil {
		r, err := a.resolver()
		if err != nil {
			return nil, err
		}
		if _, err := r.materialize(repo, repo); err != nil {
			return nil, err
		}
	}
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
		a.evaluations++
		if a.progress != nil {
			defer a.progress.Activity("Loading " + f.name)()
		}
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
	if l.name == "host_xcodes" && l == a.hostXcodes() {
		return a.xcodeTarget(), nil
	}
	f, err := a.load(l.pkg)
	if err != nil {
		return target{}, err
	}
	r := f.rules[l.name]
	if from != l.pkg && (r == nil || !a.visible(r, l.pkg, from)) {
		return target{}, fmt.Errorf("%s is not visible to //%s", l, from)
	}
	// Apply a rule transition exactly once on the incoming edge. Its own
	// implementation and all outgoing attributes see the resulting settings.
	if r != nil && r.custom != nil && r.custom.cfg != nil {
		var cfg *analyzer
		if r.custom.cfg == noneTransition {
			cfg = a.noConfig()
		} else if tr := r.custom.incoming; tr == nil {
			return target{}, fmt.Errorf("%s: %w", l, r.selectErr)
		} else if tr.result != nil {
			cfg = tr.result
		} else {
			if a.active[l] {
				return target{}, fmt.Errorf("dependency cycle at %s", l)
			}
			a.active[l] = true
			err := a.incomingAttrs(l.pkg, r.custom)
			delete(a.active, l)
			if err != nil {
				return target{}, fmt.Errorf("%s: %w", l, err)
			}
			branches, err := a.transition(r.custom.cfg, tr.attrs, true)
			if err != nil {
				return target{}, fmt.Errorf("%s: %w", l, err)
			}
			cfg = branches[0].cfg
			tr.result, tr.attrs = cfg, nil
		}
		if cfg != a {
			a = cfg
			f, err = a.load(l.pkg)
			if err != nil {
				return target{}, err
			}
			r = f.rules[l.name]
		}
	}
	if r != nil && r.name != l.name {
		_, err := a.resolveConfigured(label{l.pkg, r.name}, r)
		if err != nil {
			return target{}, err
		}
		return target{class: "generated file", generator: a, files: []string{a.binPrefix() + path.Join(l.pkg, l.name)}}, nil
	}
	return a.resolveConfigured(l, r)
}

func (a *analyzer) resolveConfigured(l label, r *rule) (target, error) {
	if t, ok := a.done[l]; ok {
		a.mappingScope.add(l, t.mappingDeps)
		return t, nil
	}
	if a.active[l] {
		return target{}, fmt.Errorf("dependency cycle at %s", l)
	}
	a.active[l] = true
	defer delete(a.active, l)
	var t target
	var err error
	if r == nil || r.kind == "source" {
		if err := a.checkBoundary(l); err != nil {
			return target{}, err
		}
		src := path.Join(l.pkg, l.name)
		if strings.HasPrefix(src, "bazel-out/") {
			return target{}, fmt.Errorf("reserved source path %s", src)
		}
		a.graph.Sources = append(a.graph.Sources, src)
		t.class = "source file"
		t.files = []string{src}
	} else {
		parent := a.mappingScope
		repo, _ := splitRepository(l.pkg)
		a.mappingScope = mappingDeps{repo: repo}
		t, err = a.resolveRule(l, r)
		if len(a.mappingScope.deps) != 0 {
			scope := a.mappingScope
			t.mappingDeps = &scope
		}
		a.mappingScope = parent
		if err != nil {
			return target{}, fmt.Errorf("%s: %w", l, err)
		}
		// Only the implicit ctx.attr.shard_count default may be negative.
		if r.shardCount < 0 {
			return target{}, fmt.Errorf("%s: shard_count must not be negative", l)
		}
		if r.shardCount > 50 {
			return target{}, fmt.Errorf("%s: shard_count cannot request more than 50 shards", l)
		}
		if r.kind != "alias" {
			t.cfg = a
		}
		if r.custom != nil {
			t.class = r.custom.class
		} else if r.kind != "alias" {
			t.class = r.kind
		}
		if a.opts.Command != "build" && len(t.programs) == 1 && r.kind != "alias" && r.kind != "test_suite" {
			if a.opts.Command == "test" && r.shardCount > 1 {
				if a.graph.ProgramShards == nil {
					a.graph.ProgramShards = make(map[string]int)
				}
				a.graph.ProgramShards[t.programs[0]] = int(r.shardCount)
			}
			if info, ok := t.providers[runEnvironmentInfo.key].(*runEnvironment); ok && len(info.entries) != 0 {
				if a.graph.ProgramEnv == nil {
					a.graph.ProgramEnv = make(map[string][]string)
				}
				a.graph.ProgramEnv[t.programs[0]] = info.entries
			}
			if v := a.settings[testArgOption]; r.isTest() && v != nil {
				var args stringList
				if err := args.Unpack(v); err != nil {
					return target{}, err
				}
				if a.graph.ProgramArgs == nil {
					a.graph.ProgramArgs = make(map[string][]string)
				}
				program := t.programs[0]
				a.graph.ProgramArgs[program] = append(a.graph.ProgramArgs[program], args...)
			}
			if a.graph.Runfiles == nil {
				a.graph.Runfiles = make(map[string]runfileManifest)
			}
			m := t.manifest()
			m.Files = unique(append(m.Files, t.programs[0]))
			m.shadowed = nil
			a.graph.Runfiles[t.programs[0]] = m
		}
	}
	a.done[l] = t
	a.mappingScope.add(l, t.mappingDeps)
	return t, nil
}

// Registration scans and config_setting_group aliases read native attributes
// directly, without necessarily visiting the rule as a configured target.
func (a *analyzer) resolvePending(pkg string, r *rule) error {
	if r.pendingSelect != nil {
		if r.selectErr != nil {
			return r.selectErr
		}
		r.selectErr = fmt.Errorf("cyclic select at //%s:%s", pkg, r.name)
		f := a.files[pkg]
		p := loader{a: a, pkg: pkg, conditions: f.conditions, rules: f.rules, configured: true}
		for _, pair := range *r.pendingSelect {
			if expr, ok := pair[1].(*selectExpr); ok {
				value, err := expr.resolve(&p)
				if err != nil {
					r.selectErr = err
					return err
				}
				pair[1] = value
			}
		}
		// Decode the chosen values with the native rule's usual schema,
		// without registering its name and outputs a second time.
		p.visibility = r.visibility
		if r.metadata != nil {
			p.metadata = r.metadata.labels
		}
		resolved := rule{kind: r.kind}
		if err := p.unpackNative(&resolved, *r.pendingSelect); err != nil {
			r.selectErr = err
			return err
		}
		*r = resolved
	}
	return r.selectErr
}

func (a *analyzer) resolveRule(l label, r *rule) (target, error) {
	if err := a.resolvePending(l.pkg, r); err != nil {
		return target{}, err
	}
	// An alias in target_compatible_with may select a constraint in a
	// different package, or refer forward in this one. Resolve it only
	// for requested targets, after the incoming transition.
	if r.kind != "toolchain" && len(r.targetConstraints) != 0 {
		p := loader{a: a, pkg: l.pkg, configured: true}
		match, err := p.matchConstraints(r.targetConstraints)
		if err != nil {
			return target{}, err
		}
		if !match {
			return target{}, fmt.Errorf("incompatible target constraints %v", r.targetConstraints)
		}
	}
	if r.custom != nil {
		return a.resolveCustom(l, r)
	}
	if r.flag != nil {
		info := starlarkstruct.FromStringDict(featureFlagInfo, starlark.StringDict{"value": r.flag.value})
		return target{providers: starlark.StringDict{featureFlagInfo.key: info}}, nil
	}
	binPrefix := a.binPrefix()
	locations := make(map[label][]string)
	var links runfileLinks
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
			if !runtime && r.outputGroup != "" && r.outputGroup != "default" {
				groups, ok := t.providers["OutputGroupInfo"].(starlark.HasAttrs)
				if !ok {
					continue
				}
				value, _ := groups.Attr(r.outputGroup)
				if value == nil {
					continue
				}
				group, ok := value.(*fileSet)
				if !ok || group.elementType != "" {
					return nil, fmt.Errorf("%s: expected file depset for output group %s", dep, r.outputGroup)
				}
				t = target{defaults: group}
			}
			// Follow producer inputs only when an output is requested. An
			// aspect can inspect a whole chain of genrules and filegroups.
			if !runtime && (r.kind == "filegroup" || r.kind == "genrule") {
				if t.defaults != nil {
					t.files = t.defaults.appendNames(nil)
				}
			} else {
				t.files = a.materialize(t)
			}
			locations[dep] = t.files
			files = append(files, t.files...)
			if runtime {
				if t.dataSet != nil {
					start := len(files)
					files = t.dataSet.files.appendNames(files)
					t.links = t.dataSet.links
					a.materializeFiles(files[start:])
				} else {
					files = append(files, t.runfiles...)
				}
				if err := links.merge(t.links); err != nil {
					return nil, err
				}
			}
		}
		return unique(files), nil
	}
	if r.kind == "alias" {
		dep, err := a.parseLabel(l.pkg, r.actual)
		if err != nil {
			return target{}, err
		}
		t, err := a.resolve(dep, l.pkg)
		if t.actual == nil {
			t.actual = &dep
		}
		return t, err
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
			a.materialize(child)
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
	var tools []string
	var toolInputs *[]string
	if r.kind == "genrule" {
		toolInputs = &tools
	}
	vars, err := a.templateVariables(l.pkg, r.templateDeps, toolInputs)
	if err != nil {
		return target{}, err
	}
	if len(r.args) > 0 {
		if err := a.programArgs(l.pkg, binPrefix+path.Join(l.pkg, l.name), r.args, locations); err != nil {
			return target{}, err
		}
	}
	switch r.kind {
	case "toolchain_type", "toolchain":
		return target{}, nil
	case "constraint_setting":
		info, err := a.constraintSetting(l, r)
		if err != nil {
			return target{}, err
		}
		info.hasDefault = starlark.Bool(info.defaultValue.name != "")
		return target{providers: starlark.StringDict{constraintSettingInfo.key: info}}, nil
	case "platform":
		var levels platformLevels
		if _, err := a.platformConstraints(l, make(map[label]bool), &levels); err != nil {
			return target{}, err
		}
		info := platformValue{a.platformFields(), l, levels.String()}
		return target{providers: starlark.StringDict{platformInfo.key: info}}, nil
	case "cc_toolchain_alias":
		selected, err := a.requiredToolchain(cppToolchainType)
		if err != nil {
			return target{}, err
		}
		return selected.target, nil
	case "constraint_value":
		p := loader{a: a}
		info, err := p.constraintValue(l, r)
		if err != nil {
			return target{}, err
		}
		return target{providers: starlark.StringDict{constraintValueInfo.key: info}}, nil
	case "proto_library", "cc_proto_library":
		return a.resolveProto(l, r, srcs)
	case "filegroup", "sh_library", "py_library", "package_group":
		return target{files: srcs, runfiles: runtimeFiles, links: links}, nil
	case "py_binary", "py_test":
		t, err := a.python(l, r.main, srcs, runtimeFiles)
		t.links = links
		return t, err
	case "java_binary", "java_library", "java_test", "java_plugin", "java_import":
		r.java.opts, err = a.expandTokens(l.pkg, r.java.opts, locations, vars, false)
		if err != nil {
			return target{}, err
		}
		r.java.flags, err = a.expandTokens(l.pkg, r.java.flags, locations, vars, true)
		if err != nil {
			return target{}, err
		}
		t, err := a.compileJava(l, r, srcs, runtimeFiles)
		t.links = links
		return t, err
	case "sh_binary", "sh_test":
		if len(srcs) != 1 {
			return target{}, fmt.Errorf("expected one script")
		}
		out := binPrefix + path.Join(l.pkg, l.name)
		a.graph.Actions = append(a.graph.Actions, action{Inputs: srcs, Outputs: []string{out}, Link: shellLink})
		return target{files: []string{out}, programs: []string{out}, runfiles: unique(append(runtimeFiles, srcs...)), links: links}, nil
	case "cc_binary", "cc_library", "cc_test":
		if a.cpu() != "k8" {
			return target{}, fmt.Errorf("no C++ toolchain for CPU %s", a.cpu())
		}
		if a.platform != nil && !a.targetCompatible(l.pkg, []string{"@platforms//cpu:x86_64", "@platforms//os:linux"}) {
			return target{}, fmt.Errorf("no local C++ toolchain for platform %s", a.settings[platformsOption])
		}
		hdrs, err := get(r.cc.hdrs, false)
		if err != nil {
			return target{}, err
		}
		textual, err := get(r.cc.textual, false)
		if err != nil {
			return target{}, err
		}
		if len(r.cc.linkerInputs) != 0 {
			// Keep generated files deferred until a link actually consumes
			// them. Merely inspecting CcInfo must not run their producers.
			r.cc.linkFiles = &fileSet{}
			for _, text := range r.cc.linkerInputs {
				dep, err := a.parseLabel(l.pkg, text)
				if err != nil {
					return target{}, err
				}
				child, err := a.resolve(dep, l.pkg)
				if err != nil {
					return target{}, err
				}
				files := a.dependency(dep, child).files
				locations[dep] = files.appendNames(nil)
				r.cc.linkFiles.transitive = append(r.cc.linkFiles.transitive, files)
			}
		}
		ctx := makeContext{analyzer: a, pkg: l.pkg, binPrefix: binPrefix, locations: locations, vars: vars}
		if err := ctx.expandCCOptions(r.cc); err != nil {
			return target{}, err
		}
		t, err := a.compile(l, r, srcs, hdrs, textual, runtimeFiles, nil)
		if err == nil {
			err = t.links.merge(links)
		}
		return t, err
	}
	var run *runAction
	if len(r.tools) > 0 {
		cfg, err := a.execution()
		if err != nil {
			return target{}, err
		}
		for _, text := range r.tools {
			dep, err := a.parseLabel(l.pkg, text)
			if err != nil {
				return target{}, err
			}
			tool, err := cfg.resolve(dep, l.pkg)
			if err != nil {
				return target{}, err
			}
			tool.files = cfg.materialize(tool)
			locations[dep] = tool.files
			if len(tool.programs) == 1 {
				// Executable targets may also export non-executable files,
				// such as a java_binary's class JAR.
				locations[dep] = tool.programs
			}
			tools = append(tools, tool.files...)
			if len(tool.programs) == 1 && len(tool.runfiles)+len(tool.links.paths) != 0 {
				if run == nil {
					run = &runAction{DefaultEnv: true}
				}
				if err := run.addRunfiles(&a.graph, tool.programs[0], tool.manifest()); err != nil {
					return target{}, err
				}
				tools = append(tools, tool.manifest().inputs()...)
			}
		}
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
	cmd, err := a.expand(r.cmd, l.pkg, t.files, srcs, locations, vars)
	if err != nil {
		return target{}, err
	}
	act := action{Inputs: unique(append(srcs, tools...)), Outputs: t.files, Command: cmd, Run: run}
	if r.message != "" {
		a.graph.actionMessage(l, &act, r.message+" %{label}")
	}
	// Bazel's Linux CommandHelper counts the setup prefix toward its 64k
	// threshold. The generated script is itself a cached build product.
	const setup = "source " + genruleSetup + "; "
	if len(setup)+len(cmd) > 64000 {
		shell := a.base.opts.ShellExecutable
		if shell == "" {
			shell = os.Getenv("FAZEL_SCRIPT_SHELL")
		}
		if shell == "" {
			shell = "/bin/bash"
		}
		act.Script = binPrefix + path.Join(l.pkg, l.name+".genrule_script.sh")
		act.Command = ""
		act.Inputs = append(act.Inputs, act.Script)
		script := action{
			Outputs: []string{act.Script},
			Text:    &textAction{Content: "#!" + shell + "\n" + setup + cmd},
		}
		if err := a.deferAction(script); err != nil {
			return target{}, err
		}
	}
	// An aspect can consume the generating rule's metadata without
	// requesting any of the command's outputs.
	if err := a.deferAction(act); err != nil {
		return target{}, err
	}
	if r.executable {
		t.programs = t.files
	}
	return t, nil
}

func (a *analyzer) deferAction(act action) error {
	if a.producers == nil {
		a.producers = make(map[string]*action)
	}
	producer := act
	for _, name := range act.Outputs {
		if a.producers[name] != nil {
			return fmt.Errorf("conflicting output %s", name)
		}
		a.producers[name] = &producer
	}
	return nil
}

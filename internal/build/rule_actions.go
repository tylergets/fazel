package build

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

// File values can travel through providers. Deferred tree mappers also
// need the declaring label and short path when reconstructing members.
type ruleFile struct {
	name, short        string
	owner              label
	directory, symlink bool
	memberOffset       int32
}

func (f *ruleFile) member(name string) *ruleFile {
	return &ruleFile{name: name, short: f.short + name[len(f.name):], owner: f.owner, memberOffset: int32(len(f.name) + 1)}
}

func (*ruleFile) Type() string { return "File" }
func (f *ruleFile) String() string {
	if isStatusFile(f.name) {
		return "<generated file " + f.short + ">"
	}
	return f.name
}
func (*ruleFile) Freeze()                 {}
func (*ruleFile) Truth() starlark.Bool    { return true }
func (f *ruleFile) Hash() (uint32, error) { return starlark.String(f.name).Hash() }
func (f *ruleFile) Cmp(other starlark.Value, _ int) (int, error) {
	return strings.Compare(f.name, other.(*ruleFile).name), nil
}
func (*ruleFile) AttrNames() []string {
	return []string{"basename", "dirname", "extension", "is_directory", "is_source", "is_symlink", "owner", "path", "root", "short_path", "tree_relative_path"}
}
func (f *ruleFile) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(path.Base(f.name)), nil
	case "dirname":
		dir, _ := path.Split(f.name)
		return starlark.String(strings.TrimSuffix(dir, "/")), nil
	case "root":
		root := ""
		if isStatusFile(f.name) {
			root = "bazel-out"
		} else if strings.HasPrefix(f.name, "bazel-out/") {
			if dir, _, ok := strings.Cut(f.name, "/bin/"); ok {
				root = dir + "/bin"
			}
		}
		return record("root", starlark.StringDict{"path": starlark.String(root)}), nil
	case "extension":
		return starlark.String(strings.TrimPrefix(path.Ext(f.name), ".")), nil
	case "is_directory":
		return starlark.Bool(f.directory), nil
	case "is_symlink":
		return starlark.Bool(f.symlink), nil
	case "is_source":
		return starlark.Bool(!strings.HasPrefix(f.name, "bazel-out/")), nil
	case "owner":
		if f.owner.name == "" {
			return starlark.None, nil
		}
		return labelValue{f.owner}, nil
	case "path":
		return starlark.String(f.name), nil
	case "short_path":
		return starlark.String(f.short), nil
	case "tree_relative_path":
		if f.memberOffset == 0 {
			return nil, fmt.Errorf("%s is not a tree artifact member", f)
		}
		return starlark.String(f.name[f.memberOffset:]), nil
	}
	return nil, nil
}

var defaultInfoBuiltin = starlark.NewBuiltin("DefaultInfo", defaultInfo)

func defaultInfo(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var files *fileSet
	var executable *ruleFile
	var runfiles, data, defaults *ruleRunfiles
	if err := starlark.UnpackArgs("DefaultInfo", args, kwargs, "files??", &files, "executable??", &executable,
		"runfiles??", &runfiles, "data_runfiles??", &data, "default_runfiles??", &defaults); err != nil {
		return nil, err
	}
	fields := starlark.StringDict{}
	if files != nil {
		if files.elementType != "" {
			return nil, fmt.Errorf("DefaultInfo.files requires a file depset")
		}
		fields["files"] = files
	}
	if executable != nil {
		fields["executable"] = executable
	}
	if runfiles != nil {
		if data != nil || defaults != nil {
			return nil, fmt.Errorf("cannot combine runfiles with data_runfiles or default_runfiles")
		}
		defaults = runfiles
	} else if data != nil || defaults != nil {
		if data == nil {
			data = runfilesValue(new(fileSet))
		}
		fields["data_runfiles"] = data
	}
	if defaults != nil {
		fields["runfiles"] = defaults
	}
	return record("DefaultInfo", fields), nil
}

type ruleActions struct {
	inspection   *actionInspection
	registered   []registeredAction
	analyzer     *analyzer
	owner        label
	outputs      map[string]declaredOutput
	toolFiles    map[*ruleFile]runfileManifest
	templateVars map[string]string
	execGroups   *starlark.Dict
	headers      map[*fileSet]*compileHeaders
}

func (s *ruleActions) checkExecGroup(name string) error {
	if name == "" || hasExecGroup(s.execGroups, name) {
		return nil
	}
	return fmt.Errorf("unknown execution group %q", name)
}

type declaredOutput struct {
	file     *ruleFile
	producer *action
}

// Some native APIs receive only ctx.actions and need the declaring context.
type actionMethods struct {
	starlark.HasAttrs
	ctx *ruleContext
}

func (*actionMethods) Type() string { return "actions" }

func (s *ruleActions) builtins() starlark.HasAttrs {
	return record("actions", starlark.StringDict{
		"write":                      starlark.NewBuiltin("write", s.text),
		"expand_template":            starlark.NewBuiltin("expand_template", s.text),
		"transform_info_file":        starlark.NewBuiltin("transform_info_file", s.transformStatus),
		"transform_version_file":     starlark.NewBuiltin("transform_version_file", s.transformStatus),
		"template_dict":              starlark.NewBuiltin("template_dict", newTemplateDict),
		"declare_file":               starlark.NewBuiltin("declare_file", s.declareFile),
		"declare_directory":          starlark.NewBuiltin("declare_directory", s.declareFile),
		"declare_symlink":            starlark.NewBuiltin("declare_symlink", s.declareFile),
		"declare_shareable_artifact": starlark.NewBuiltin("declare_shareable_artifact", s.declareFile),
		"symlink":                    starlark.NewBuiltin("symlink", s.symlink),
		"run_shell":                  starlark.NewBuiltin("run_shell", s.runShell),
		"run":                        starlark.NewBuiltin("run", s.run),
		"args":                       starlark.NewBuiltin("args", newArgs),
	})
}

func (s *ruleActions) symlink(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var output, target *ruleFile
	var executable bool
	var progress, targetPath, targetType string
	if err := starlark.UnpackArgs("symlink", args, kwargs, "output", &output, "target_file??", &target,
		"target_path??", &targetPath, "is_executable?", &executable, "progress_message?", &progress, "target_type?", &targetType); err != nil {
		return nil, err
	}
	if output.symlink {
		// Bazel normalizes target_path lexically, without reading the
		// destination or creating an input edge, even for an absolute
		// interpreter_path in a Python virtual environment.
		dest := path.Clean(targetPath)
		if target != nil || executable || targetPath == "" || strings.IndexByte(targetPath, 0) >= 0 ||
			!path.IsAbs(dest) && !s.validRelativeLink(output, dest) ||
			(targetType != "" && targetType != "directory" && targetType != "file") {
			return nil, fmt.Errorf("invalid unresolved symlink %s -> %q", output, targetPath)
		}
		return starlark.None, s.register(&action{LinkTarget: dest}, starlark.Tuple{output}, progress)
	}
	if target == nil || targetPath != "" || targetType != "" || output.directory || target.directory {
		return nil, fmt.Errorf("expected a file symlink with target_file")
	}
	if !s.available(target) {
		return nil, fmt.Errorf("unavailable symlink target %s", target)
	}
	act := action{Link: fileLink, Inputs: []string{target.name}}
	if executable {
		act.Link = executableLink
	}
	return starlark.None, s.register(&act, starlark.Tuple{output}, progress)
}

func (s *ruleActions) validRelativeLink(output *ruleFile, relative string) bool {
	resolved := path.Join(path.Dir(output.name), relative)
	if strings.HasPrefix(resolved, s.analyzer.binPrefix()) {
		return resolved != output.name
	}
	if !strings.HasPrefix(output.short, "../") {
		// A virtual environment links from <workspace>/.../bin/ to
		// a sibling repository inside the runfiles tree.
		up := strings.Repeat("../", strings.Count(output.short, "/")+1)
		if dest, ok := strings.CutPrefix(relative, up); ok && validTargetName(dest) {
			repo, _, member := strings.Cut(dest, "/")
			if member && s.analyzer.graph.Repositories[repo] != nil {
				return true
			}
		}
	}
	repo := linkedRepository(output.name, relative)
	r := s.analyzer.graph.Repositories[repo]
	return repo != "" && r != nil && (r.Archive != nil || r.Generated != nil)
}

func (s *ruleActions) declare(name, kind string) (*ruleFile, error) {
	if !validTargetName(name) {
		return nil, fmt.Errorf("invalid output %q", name)
	}
	short := path.Join(s.owner.pkg, name)
	if kind == "declare_shareable_artifact" {
		// rules_cc collects shared libraries in one configuration-wide
		// directory, regardless of the package that declares the symlink.
		if !strings.HasPrefix(name, "_solib_k8/") {
			return nil, fmt.Errorf("unsupported shareable artifact %q", name)
		}
		short = name
	} else if err := s.analyzer.checkBoundary(label{s.owner.pkg, name}); err != nil {
		return nil, err
	}
	full := s.analyzer.binPrefix() + short
	directory, symlink := kind == "declare_directory", kind == "declare_symlink"
	// ts_project calls declare_file for paths already predeclared by
	// attr.output_list. Reuse the artifact, but allow only one producer.
	if prev := s.outputs[full].file; prev != nil {
		if prev.directory != directory || prev.symlink != symlink {
			return nil, fmt.Errorf("conflicting output types for %s", full)
		}
		return prev, nil
	}
	if s.outputs == nil {
		s.outputs = make(map[string]declaredOutput)
	}
	f := &ruleFile{name: full, short: shortPath(short), owner: s.owner, directory: directory, symlink: symlink}
	s.outputs[full] = declaredOutput{file: f}
	return f, nil
}

func (s *ruleActions) declareFile(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var sibling *ruleFile
	param := "filename"
	if fn.Name() == "declare_directory" {
		param = "dirname"
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, param, &name, "sibling??", &sibling); err != nil {
		return nil, err
	}
	if sibling != nil {
		if sibling.owner.pkg != s.owner.pkg || !validTargetName(name) {
			return nil, fmt.Errorf("invalid sibling output %q beside %s", name, sibling)
		}
		base := sibling.short
		if s.owner.pkg != "" {
			base = strings.TrimPrefix(base, shortPath(s.owner.pkg)+"/")
		}
		name = path.Join(path.Dir(base), name)
	}
	return s.declare(name, fn.Name())
}

func (s *ruleActions) register(act *action, outputs starlark.Iterable, progress string) error {
	return s.registerAction(act, outputs, progress, nil)
}

func (s *ruleActions) registerAction(act *action, outputs starlark.Iterable, progress string, arguments *starlark.List) error {
	reg := registeredAction{act: act}
	if err := reg.addArguments(arguments); err != nil {
		return err
	}
	var previous *action
	for value := range starlark.Elements(outputs) {
		f, ok := value.(*ruleFile)
		if !ok {
			return fmt.Errorf("expected File output")
		}
		out := s.outputs[f.name]
		if out.file != f {
			return fmt.Errorf("undeclared output %s", f)
		}
		if len(act.Outputs) == 0 {
			previous = out.producer
		} else if out.producer == act {
			continue // repeated entry in this action's output list
		} else if out.producer != previous {
			return fmt.Errorf("conflicting output %s", f)
		}
		if f.symlink != (act.LinkTarget != "") {
			return fmt.Errorf("expected a symlink action for %s", f)
		}
		if f.directory {
			if act.Text != nil {
				return fmt.Errorf("expected a run action for directory %s", f)
			}
			act.Trees = append(act.Trees, f.name)
		}
		act.Outputs = append(act.Outputs, f.name)
		if previous == nil {
			s.outputs[f.name] = declaredOutput{f, act}
		}
	}
	if len(act.Outputs) == 0 {
		return fmt.Errorf("action requires at least one output")
	}
	if act.Run != nil && act.Run.UnusedInputs != nil {
		if err := act.validateUnusedInputs(); err != nil {
			return err
		}
	}
	if previous != nil {
		act.Outputs, act.Trees = unique(act.Outputs), unique(act.Trees)
	}
	if len(act.Outputs) == 1 && len(act.Trees) == 1 {
		// Preserve existing single-tree action keys and direct cache reads.
		act.Directory, act.Trees = true, nil
	}
	// A single rule can copy the same source both as an asset and as data.
	// Compare only after collecting all outputs, including tree types.
	if previous != nil {
		if !previous.shareableWith(act) {
			return fmt.Errorf("conflicting output %s", act.Outputs[0])
		}
		return nil
	}
	if progress != "" {
		s.analyzer.graph.actionMessage(s.owner, act, progress)
	}
	if s.inspection != nil {
		s.inspectAction(reg)
	} else {
		s.registered = append(s.registered, reg)
	}
	return nil
}

// Bazel expands the primary input and output to exec paths. An action
// without an input leaves %{input} literal.
func (g *graph) actionMessage(owner label, act *action, message string) {
	if strings.Contains(message, "%{label}") {
		name := owner.String()
		if repo, _ := splitRepository(owner.pkg); repo != "" {
			name = labelValue{owner}.String()
		}
		message = strings.ReplaceAll(message, "%{label}", name)
	}
	if len(act.Inputs) != 0 {
		message = strings.ReplaceAll(message, "%{input}", act.Inputs[0])
	}
	if g.Messages == nil {
		g.Messages = make(map[string]string)
	}
	g.Messages[act.Outputs[0]] = strings.ReplaceAll(message, "%{output}", act.Outputs[0])
}

func (s *ruleActions) inputPaths(inputs starlark.Iterable) ([]string, error) {
	var names []string
	for item := range starlark.Elements(inputs) {
		f, ok := item.(*ruleFile)
		if !ok || !s.available(f) {
			return nil, fmt.Errorf("unavailable input %s", item)
		}
		names = append(names, f.name)
	}
	return unique(names), nil
}

func (s *ruleActions) available(f *ruleFile) bool {
	if s.inspection != nil {
		s.inspection.files[f.name] = f
	}
	out, local := s.outputs[f.name]
	return !local || out.producer != nil
}

func sequence(value starlark.Value) (starlark.Iterable, error) {
	switch v := value.(type) {
	case *starlark.List:
		return v, nil
	case starlark.Tuple:
		return v, nil
	case *fileSet:
		return v.flatten(), nil
	}
	return nil, fmt.Errorf("expected list or depset, got %s", value.Type())
}

func (s *ruleActions) runShell(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := checkSubruleAction(thread, kwargs); err != nil {
		return nil, err
	}
	var outputs, arguments *starlark.List
	var inputs, tools starlark.Value = starlark.Tuple{}, starlark.Tuple{}
	var command, progress, group string
	mnemonic := "Action"
	var toolchain labelText
	var env, requirements *starlark.Dict
	var resourceSet starlark.Callable
	run := new(runAction)
	if err := starlark.UnpackArgs("run_shell", args, kwargs, "outputs", &outputs, "command", &command,
		"inputs?", &inputs, "arguments?", &arguments, "progress_message??", &progress, "use_default_shell_env?", &run.DefaultEnv,
		"tools?", &tools, "mnemonic??", &mnemonic, "execution_requirements??", &requirements, "toolchain??", &toolchain,
		"exec_group??", &group, "env??", &env, "resource_set??", &resourceSet); err != nil {
		return nil, err
	}
	if err := s.checkExecGroup(group); err != nil {
		return nil, err
	}
	files, err := sequence(inputs)
	if err != nil {
		return nil, err
	}
	names, err := s.inputPaths(files)
	if err != nil {
		return nil, err
	}
	// Unlike genrule, run_shell uses plain bash -c. When passing arguments
	// the empty $0 keeps the first argument at $1.
	act := action{Inputs: names, Args: []string{s.analyzer.base.opts.shell(), "-c", command}, mnemonic: mnemonic, Run: run}
	if err := act.configureRun(env, requirements); err != nil {
		return nil, err
	}
	if tools.Truth() {
		if err := s.addTools(&act, tools); err != nil {
			return nil, err
		}
		act.Inputs = unique(act.Inputs)
	}
	if arguments != nil && arguments.Len() > 0 {
		act.Args = append(act.Args, "")
	}
	return starlark.None, s.registerAction(&act, outputs, progress, arguments)
}

// Both run and run_shell snapshot their environment during analysis. Keep
// the sorted entries and the default PATH request in the action cache key.
func (act *action) configureRun(env, req *starlark.Dict) error {
	if env != nil && env.Len() != 0 {
		entries, err := environmentEntries(env)
		if err != nil {
			return err
		}
		act.Run.Env = entries
	}
	if req == nil {
		return nil
	}
	for _, pair := range req.Items() {
		key, ok := starlark.AsString(pair[0])
		if !ok || pair[1].Type() != "string" {
			return fmt.Errorf("execution_requirements must map strings to strings")
		}
		switch key {
		case "no-cache":
			act.NoCache = true
		case "no-remote", "no-remote-cache", "local":
			act.NoRemote = true
		case "no-sandbox":
			act.NoSandbox = true
		case "no-remote-exec":
			// Already executed locally.
		case "supports-path-mapping":
			// Optional capability; the executor uses unmapped paths.
		case "supports-workers", "supports-multiplex-workers", "supports-multiplex-sandboxing", "supports-worker-cancellation", "requires-worker-protocol":
			// These describe the optional worker strategy. Local spawns use
			// the tool's ordinary command line, including its parameter file.
		default:
			return fmt.Errorf("unsupported execution requirement %q", key)
		}
	}
	return nil
}

// These fields, like the argv and the tool's own bytes, participate in the
// action key. A changed runtime dependency must invalidate the generator.
type runAction struct {
	Env          []string                   `json:",omitempty"`
	UnusedInputs *unusedInputsList          `json:",omitempty"`
	DefaultEnv   bool                       `json:",omitempty"`
	Workspace    string                     `json:",omitempty"`
	Runfiles     map[string]runfileManifest `json:",omitempty"`
	Deferred     []argChunk                 `json:",omitempty"`
	ParamLimit   int                        `json:",omitempty"`
}

func (r *runAction) addRunfiles(g *graph, program string, files runfileManifest) error {
	if r.Runfiles == nil {
		ws, err := g.workspace()
		if err != nil {
			return err
		}
		r.Workspace = ws
		r.Runfiles = make(map[string]runfileManifest)
	}
	r.Runfiles[program] = files
	return nil
}

func environmentEntries(env *starlark.Dict) ([]string, error) {
	entries := make([]string, 0, env.Len())
	for key, value := range env.Entries() {
		k, kok := starlark.AsString(key)
		v, vok := starlark.AsString(value)
		if !kok || !vok || k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("invalid environment entry %s", key)
		}
		entries = append(entries, k+"="+v)
	}
	slices.Sort(entries)
	return entries, nil
}

func (s *ruleActions) run(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := checkSubruleAction(thread, kwargs); err != nil {
		return nil, err
	}
	var executable starlark.Value
	var inputs, tools starlark.Value = starlark.Tuple{}, starlark.Tuple{}
	var outputs, arguments *starlark.List
	var env, requirements *starlark.Dict
	var progress, group string
	var toolchain labelText
	var unusedInputs *ruleFile
	var resourceSet starlark.Callable
	act := action{Run: new(runAction), mnemonic: "Action"}
	if err := starlark.UnpackArgs("run", args, kwargs, "outputs", &outputs, "executable", &executable,
		"inputs?", &inputs, "tools?", &tools, "arguments?", &arguments, "mnemonic??", &act.mnemonic,
		"progress_message??", &progress, "use_default_shell_env?", &act.Run.DefaultEnv, "env??", &env,
		"execution_requirements??", &requirements, "toolchain??", &toolchain, "resource_set??", &resourceSet,
		"unused_inputs_list??", &unusedInputs, "exec_group??", &group); err != nil {
		return nil, err
	}
	if err := s.checkExecGroup(group); err != nil {
		return nil, err
	}
	if unusedInputs != nil && (unusedInputs.directory || unusedInputs.symlink) {
		return nil, fmt.Errorf("unused_inputs_list must be a regular file")
	}
	if err := act.configureRun(env, requirements); err != nil {
		return nil, err
	}
	files, err := sequence(inputs)
	if err != nil {
		return nil, err
	}
	act.Inputs, err = s.inputPaths(files)
	if err != nil {
		return nil, err
	}
	numInputs := len(act.Inputs)
	if err := s.addTools(&act, tools); err != nil {
		return nil, err
	}
	switch v := executable.(type) {
	case *ruleFile, *filesToRun:
		name, err := s.addTool(&act, v)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(name, "/") {
			name = "./" + name
		}
		act.Args = []string{name}
	case starlark.String:
		if v == "" {
			return nil, fmt.Errorf("empty executable")
		}
		act.Args = []string{string(v)}
	default:
		return nil, fmt.Errorf("expected executable File, FilesToRunProvider or string, got %s", v.Type())
	}
	if unusedInputs != nil {
		// A tool may also appear in the data files (e.g. Node in a JS
		// image). Keep the tool dependency even if its data copy is unused.
		act.Run.UnusedInputs = &unusedInputsList{unusedInputs.name, slices.Clone(act.Inputs[numInputs:])}
	}
	act.Inputs = unique(act.Inputs)
	return starlark.None, s.registerAction(&act, outputs, progress, arguments)
}

func (s *ruleActions) addTool(act *action, item starlark.Value) (string, error) {
	var f *ruleFile
	var files runfileManifest
	switch tool := item.(type) {
	case *ruleFile:
		f, files = tool, s.toolFiles[tool]
	case *filesToRun:
		executable, _ := tool.Attr("executable")
		f, _ = executable.(*ruleFile)
		if r := tool.dep.runtime; r != nil {
			files = r.manifest
		}
	}
	if f == nil || !s.available(f) {
		return "", fmt.Errorf("unavailable tool %s", item)
	}
	act.Inputs = append(act.Inputs, f.name)
	if len(files.Files)+len(files.Roots) > 0 {
		if err := act.Run.addRunfiles(&s.analyzer.graph, f.name, files); err != nil {
			return "", err
		}
		act.Inputs = append(act.Inputs, files.inputs()...)
	}
	return f.name, nil
}

func (s *ruleActions) addTools(act *action, tools starlark.Value) error {
	items, err := sequence(tools)
	if err != nil {
		return err
	}
	for item := range starlark.Elements(items) {
		if _, err := s.addTool(act, item); err != nil {
			return err
		}
	}
	return nil
}

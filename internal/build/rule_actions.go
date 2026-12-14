package build

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// File values can travel through providers. Only the execution path enters
// the action graph; Starlark cannot construct a File from a string.
type ruleFile struct {
	name, short        string
	owner              label
	directory, symlink bool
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
	return []string{"basename", "dirname", "extension", "is_directory", "is_source", "is_symlink", "owner", "path", "root", "short_path"}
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
		if files.provider != "" {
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
	analyzer  *analyzer
	owner     label
	outputs   map[string]declaredOutput
	toolFiles map[*ruleFile]runfileManifest
}

type declaredOutput struct {
	file     *ruleFile
	producer *action
}

func (s *ruleActions) builtins() starlark.Value {
	return record("actions", starlark.StringDict{
		"write":             starlark.NewBuiltin("write", s.text),
		"expand_template":   starlark.NewBuiltin("expand_template", s.text),
		"declare_file":      starlark.NewBuiltin("declare_file", s.declareFile),
		"declare_directory": starlark.NewBuiltin("declare_directory", s.declareFile),
		"declare_symlink":   starlark.NewBuiltin("declare_symlink", s.declareFile),
		"symlink":           starlark.NewBuiltin("symlink", s.symlink),
		"run_shell":         starlark.NewBuiltin("run_shell", s.runShell),
		"run":               starlark.NewBuiltin("run", s.run),
		"args":              starlark.NewBuiltin("args", newArgs),
	})
}

func (s *ruleActions) symlink(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var output, target *ruleFile
	var executable bool
	var progress, relative, targetType string
	if err := starlark.UnpackArgs("symlink", args, kwargs, "output", &output, "target_file??", &target,
		"target_path??", &relative, "is_executable?", &executable, "progress_message?", &progress, "target_type?", &targetType); err != nil {
		return nil, err
	}
	if output.symlink {
		// Unlike target_file, target_path may point at a sibling output
		// that isn't built. Preserve its spelling and don't add an edge.
		resolved := path.Join(path.Dir(output.name), relative)
		if target != nil || executable || relative == "" || path.IsAbs(relative) ||
			!strings.HasPrefix(resolved, s.analyzer.binPrefix()) || resolved == output.name ||
			(targetType != "" && targetType != "directory" && targetType != "file") {
			return nil, fmt.Errorf("invalid unresolved symlink %s -> %q", output, relative)
		}
		return starlark.None, s.register(&action{LinkTarget: relative}, starlark.Tuple{output}, progress)
	}
	if target == nil || relative != "" || targetType != "" || output.directory || target.directory {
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

func (s *ruleActions) declare(name, kind string) (*ruleFile, error) {
	if !validPath(name) {
		return nil, fmt.Errorf("invalid output %q", name)
	}
	if err := s.analyzer.checkBoundary(label{s.owner.pkg, name}); err != nil {
		return nil, err
	}
	short := path.Join(s.owner.pkg, name)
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
		if sibling.owner.pkg != s.owner.pkg || !validPath(name) {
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
	for value := range starlark.Elements(outputs) {
		f, ok := value.(*ruleFile)
		if !ok {
			return fmt.Errorf("expected File output")
		}
		if out := s.outputs[f.name]; out.file != f || out.producer != nil {
			return fmt.Errorf("undeclared or duplicate output %s", f)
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
		s.outputs[f.name] = declaredOutput{f, act}
	}
	if len(act.Outputs) == 0 {
		return fmt.Errorf("action requires at least one output")
	}
	if len(act.Outputs) == 1 && len(act.Trees) == 1 {
		// Preserve existing single-tree action keys and direct cache reads.
		act.Directory, act.Trees = true, nil
	}
	if progress != "" {
		s.analyzer.graph.actionMessage(s.owner, act, progress)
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

func newArgs(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs("args", args, kwargs); err != nil {
		return nil, err
	}
	values := starlark.NewList(nil)
	var obj *starlarkstruct.Struct
	add := func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var first, second starlark.Value
		expand := true
		var before string
		var mapper starlark.Callable
		params := []any{"arg_name_or_value", &first, "value?", &second}
		if fn.Name() == "add_all" {
			params = append(params, "expand_directories?", &expand, "before_each?", &before, "map_each??", &mapper)
		}
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
			return nil, err
		}
		var flag starlark.Value
		if second != nil {
			if _, ok := starlark.AsString(first); !ok {
				return nil, fmt.Errorf("expected argument name")
			}
			flag, first = first, second
		}
		var items starlark.Iterable = starlark.Tuple{first}
		if fn.Name() == "add_all" {
			var err error
			items, err = sequence(first)
			if err != nil {
				return nil, err
			}
		}
		// A mapper can drop every item, in which case the flag is omitted.
		emit := func(value starlark.Value) error {
			if _, ok := starlark.AsString(value); !ok {
				if mapper != nil {
					return fmt.Errorf("map_each must return a string, list of strings or None, got %s", value.Type())
				}
				return fmt.Errorf("expected string or File argument")
			}
			if flag != nil {
				if err := values.Append(flag); err != nil {
					return err
				}
				flag = nil
			}
			if before != "" {
				if err := values.Append(starlark.String(before)); err != nil {
					return err
				}
			}
			return values.Append(value)
		}
		for value := range starlark.Elements(items) {
			f, file := value.(*ruleFile)
			if file && f.directory && expand {
				return nil, fmt.Errorf("directory arguments require add_all with expand_directories=False")
			}
			if mapper != nil {
				mapped, err := starlark.Call(thread, mapper, starlark.Tuple{value}, nil)
				if err != nil {
					return nil, err
				}
				if mapped == starlark.None {
					continue
				}
				if list, ok := mapped.(*starlark.List); ok {
					for item := range list.Elements() {
						if err := emit(item); err != nil {
							return nil, err
						}
					}
					continue
				}
				value = mapped
			} else if file {
				value = starlark.String(f.name)
			}
			if err := emit(value); err != nil {
				return nil, err
			}
		}
		return obj, nil
	}
	obj = record("Args", starlark.StringDict{"add": starlark.NewBuiltin("add", add), "add_all": starlark.NewBuiltin("add_all", add), "values": values})
	return obj, nil
}

func (s *ruleActions) runShell(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var outputs, arguments *starlark.List
	var inputs, tools starlark.Value = starlark.Tuple{}, starlark.Tuple{}
	var command, progress, mnemonic string
	var useEnv bool
	var requirements *starlark.Dict
	if err := starlark.UnpackArgs("run_shell", args, kwargs, "outputs", &outputs, "command", &command,
		"inputs?", &inputs, "arguments?", &arguments, "progress_message?", &progress, "use_default_shell_env?", &useEnv,
		"tools?", &tools, "mnemonic?", &mnemonic, "execution_requirements??", &requirements); err != nil {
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
	act := action{Inputs: names, Args: []string{"bash", "-c", command}}
	if err := act.requirements(requirements); err != nil {
		return nil, err
	}
	if tools.Truth() {
		// The pinned shell supplies the tool PATH even with an empty
		// action environment. Adding tools must not change shell lookup.
		act.Run = &runAction{DefaultEnv: true}
		if err := s.addTools(&act, tools); err != nil {
			return nil, err
		}
		act.Inputs = unique(act.Inputs)
	}
	if arguments != nil && arguments.Len() > 0 {
		act.Args = append(act.Args, "")
	}
	if err := act.addArguments(arguments); err != nil {
		return nil, err
	}
	return starlark.None, s.register(&act, outputs, progress)
}

func (act *action) requirements(req *starlark.Dict) error {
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
		case "no-remote-exec", "no-sandbox":
			// Already executed locally.
		case "supports-path-mapping":
			// Optional capability; the executor uses unmapped paths.
		default:
			return fmt.Errorf("unsupported execution requirement %q", key)
		}
	}
	return nil
}

func (act *action) addArguments(arguments *starlark.List) error {
	if arguments == nil {
		return nil
	}
	for v := range arguments.Elements() {
		if arg, ok := starlark.AsString(v); ok {
			act.Args = append(act.Args, arg)
			continue
		}
		obj, ok := v.(*starlarkstruct.Struct)
		if !ok || obj.Constructor() != starlark.String("Args") {
			return fmt.Errorf("expected string or Args")
		}
		items, _ := obj.Attr("values")
		var list stringList
		if err := list.Unpack(items); err != nil {
			return err
		}
		act.Args = append(act.Args, list...)
	}
	return nil
}

// These fields, like the argv and the tool's own bytes, participate in the
// action key. A changed runtime dependency must invalidate the generator.
type runAction struct {
	Env        []string                   `json:",omitempty"`
	DefaultEnv bool                       `json:",omitempty"`
	Workspace  string                     `json:",omitempty"`
	Runfiles   map[string]runfileManifest `json:",omitempty"`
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

func (s *ruleActions) run(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var executable starlark.Value
	var inputs, tools starlark.Value = starlark.Tuple{}, starlark.Tuple{}
	var outputs, arguments *starlark.List
	var env, requirements *starlark.Dict
	var progress, mnemonic string
	var toolchain starlark.Value
	var resourceSet starlark.Callable
	act := action{Run: new(runAction)}
	if err := starlark.UnpackArgs("run", args, kwargs, "outputs", &outputs, "executable", &executable,
		"inputs?", &inputs, "tools?", &tools, "arguments?", &arguments, "mnemonic??", &mnemonic,
		"progress_message??", &progress, "use_default_shell_env?", &act.Run.DefaultEnv, "env??", &env,
		"execution_requirements??", &requirements, "toolchain??", &toolchain, "resource_set??", &resourceSet); err != nil {
		return nil, err
	}
	if toolchain != nil {
		switch toolchain.(type) {
		case starlark.String, labelValue:
			// All actions execute on the local Linux x86-64 platform.
		default:
			return nil, fmt.Errorf("expected a toolchain label, got %s", toolchain)
		}
	}
	if err := act.requirements(requirements); err != nil {
		return nil, err
	}
	if env != nil {
		for _, pair := range env.Items() {
			k, kok := starlark.AsString(pair[0])
			v, vok := starlark.AsString(pair[1])
			if !kok || !vok || k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
				return nil, fmt.Errorf("invalid action environment entry %s", pair[0])
			}
			act.Run.Env = append(act.Run.Env, k+"="+v)
		}
		slices.Sort(act.Run.Env)
	}
	files, err := sequence(inputs)
	if err != nil {
		return nil, err
	}
	act.Inputs, err = s.inputPaths(files)
	if err != nil {
		return nil, err
	}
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
	act.Inputs = unique(act.Inputs)
	if err := act.addArguments(arguments); err != nil {
		return nil, err
	}
	return starlark.None, s.register(&act, outputs, progress)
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
		if r := tool.runtime; r != nil {
			files = runfileManifest{Files: r.native, Roots: r.roots}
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

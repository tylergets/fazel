package build

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// File values carry their execution and workspace paths. Only the execution
// path enters the action graph; File identity stays local to one rule.
type ruleFile struct{ name, short string }

func (*ruleFile) Type() string            { return "File" }
func (f *ruleFile) String() string        { return f.name }
func (*ruleFile) Freeze()                 {}
func (*ruleFile) Truth() starlark.Bool    { return true }
func (f *ruleFile) Hash() (uint32, error) { return starlark.String(f.name).Hash() }
func (f *ruleFile) Cmp(other starlark.Value, _ int) (int, error) {
	return strings.Compare(f.name, other.(*ruleFile).name), nil
}
func (*ruleFile) AttrNames() []string { return []string{"basename", "path", "short_path"} }
func (f *ruleFile) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(path.Base(f.name)), nil
	case "path":
		return starlark.String(f.name), nil
	case "short_path":
		return starlark.String(f.short), nil
	}
	return nil, nil
}

// Only direct file depsets are supported. Keep the first occurrence of each
// file, in declaration order.
func directFiles(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var direct *starlark.List
	if err := starlark.UnpackArgs("depset", args, kwargs, "direct?", &direct); err != nil {
		return nil, err
	}
	var files starlark.Tuple
	if direct != nil {
		seen := map[string]bool{}
		for item := range direct.Elements() {
			f, ok := item.(*ruleFile)
			if !ok {
				return nil, fmt.Errorf("only file depsets are supported")
			}
			if !seen[f.name] {
				files = append(files, f)
				seen[f.name] = true
			}
		}
	}
	return record("depset", starlark.StringDict{"files": files}), nil
}

func defaultInfo(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var files *starlarkstruct.Struct
	if err := starlark.UnpackArgs("DefaultInfo", args, kwargs, "files", &files); err != nil {
		return nil, err
	}
	if files.Constructor() != starlark.String("depset") {
		return nil, fmt.Errorf("expected file depset")
	}
	items, _ := files.Attr("files")
	return record("DefaultInfo", starlark.StringDict{"files": items}), nil
}

type ruleActions struct {
	analyzer  *analyzer
	owner     label
	producers map[string]*action
	available map[*ruleFile]bool
	toolFiles map[*ruleFile][]string
}

func (s *ruleActions) builtins() starlark.Value {
	return record("actions", starlark.StringDict{
		"write":           starlark.NewBuiltin("write", s.text),
		"expand_template": starlark.NewBuiltin("expand_template", s.text),
		"declare_file":    starlark.NewBuiltin("declare_file", s.declareFile),
		"run_shell":       starlark.NewBuiltin("run_shell", s.runShell),
		"run":             starlark.NewBuiltin("run", s.run),
		"args":            starlark.NewBuiltin("args", newArgs),
	})
}

func (s *ruleActions) declare(name string) (*ruleFile, error) {
	if !validPath(name) {
		return nil, fmt.Errorf("invalid output %q", name)
	}
	if err := s.analyzer.checkBoundary(label{s.owner.pkg, name}); err != nil {
		return nil, err
	}
	short := path.Join(s.owner.pkg, name)
	full := s.analyzer.binPrefix() + short
	if _, ok := s.producers[full]; ok {
		return nil, fmt.Errorf("duplicate output %s", full)
	}
	s.producers[full] = nil
	return &ruleFile{full, shortPath(short)}, nil
}

func (s *ruleActions) declareFile(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackArgs("declare_file", args, kwargs, "filename", &name); err != nil {
		return nil, err
	}
	return s.declare(name)
}

func (s *ruleActions) register(act *action, outputs starlark.Iterable) error {
	for value := range starlark.Elements(outputs) {
		f, ok := value.(*ruleFile)
		if !ok {
			return fmt.Errorf("expected File output")
		}
		if producer, declared := s.producers[f.name]; !declared || producer != nil {
			return fmt.Errorf("undeclared or duplicate output %s", f)
		}
		act.Outputs = append(act.Outputs, f.name)
		s.producers[f.name] = act
		s.available[f] = true
	}
	if len(act.Outputs) == 0 {
		return fmt.Errorf("action requires at least one output")
	}
	return nil
}

func (s *ruleActions) inputPaths(inputs starlark.Iterable) ([]string, error) {
	var names []string
	for item := range starlark.Elements(inputs) {
		f, ok := item.(*ruleFile)
		if !ok || !s.available[f] {
			return nil, fmt.Errorf("unavailable input %s", item)
		}
		names = append(names, f.name)
	}
	return unique(names), nil
}

func sequence(value starlark.Value) (starlark.Iterable, error) {
	switch v := value.(type) {
	case *starlark.List:
		return v, nil
	case starlark.Tuple:
		return v, nil
	case *starlarkstruct.Struct:
		if v.Constructor() == starlark.String("depset") {
			items, _ := v.Attr("files")
			return items.(starlark.Tuple), nil
		}
	}
	return nil, fmt.Errorf("expected list or depset, got %s", value.Type())
}

func newArgs(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs("args", args, kwargs); err != nil {
		return nil, err
	}
	values := starlark.NewList(nil)
	var obj *starlarkstruct.Struct
	add := func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var first, second starlark.Value
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "arg_name_or_value", &first, "value?", &second); err != nil {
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
		for value := range starlark.Elements(items) {
			if flag != nil {
				if err := values.Append(flag); err != nil {
					return nil, err
				}
				flag = nil
			}
			if f, ok := value.(*ruleFile); ok {
				value = starlark.String(f.name)
			}
			if _, ok := starlark.AsString(value); !ok {
				return nil, fmt.Errorf("expected string or File argument")
			}
			if err := values.Append(value); err != nil {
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
	var inputs starlark.Iterable = starlark.Tuple{}
	var command, progress string
	var useEnv bool
	if err := starlark.UnpackArgs("run_shell", args, kwargs, "outputs", &outputs, "command", &command, "inputs?", &inputs, "arguments?", &arguments, "progress_message?", &progress, "use_default_shell_env?", &useEnv); err != nil {
		return nil, err
	}
	names, err := s.inputPaths(inputs)
	if err != nil {
		return nil, err
	}
	// Unlike genrule, run_shell uses plain bash -c. When passing arguments
	// the empty $0 keeps the first argument at $1.
	act := action{Inputs: names, Args: []string{"bash", "-c", command}}
	if arguments != nil && arguments.Len() > 0 {
		act.Args = append(act.Args, "")
	}
	if err := act.addArguments(arguments); err != nil {
		return nil, err
	}
	return starlark.None, s.register(&act, outputs)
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
	Env        []string            `json:",omitempty"`
	DefaultEnv bool                `json:",omitempty"`
	Workspace  string              `json:",omitempty"`
	Runfiles   map[string][]string `json:",omitempty"`
}

func (r *runAction) addRunfiles(g *graph, program string, files []string) error {
	if r.Runfiles == nil {
		ws, err := g.workspace()
		if err != nil {
			return err
		}
		r.Workspace = ws
		r.Runfiles = make(map[string][]string)
	}
	r.Runfiles[program] = files
	return nil
}

func (s *ruleActions) run(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var executable starlark.Value
	var inputs, tools starlark.Value = starlark.Tuple{}, starlark.Tuple{}
	var outputs, arguments *starlark.List
	var env *starlark.Dict
	var progress, mnemonic string
	act := action{Run: new(runAction)}
	if err := starlark.UnpackArgs("run", args, kwargs, "outputs", &outputs, "executable", &executable,
		"inputs?", &inputs, "tools?", &tools, "arguments?", &arguments, "mnemonic?", &mnemonic,
		"progress_message?", &progress, "use_default_shell_env?", &act.Run.DefaultEnv, "env??", &env); err != nil {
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
	addTool := func(value starlark.Value) error {
		f, ok := value.(*ruleFile)
		if !ok || !s.available[f] {
			return fmt.Errorf("unavailable tool %s", value)
		}
		act.Inputs = append(act.Inputs, f.name)
		if runtime := s.toolFiles[f]; len(runtime) > 0 {
			if err := act.Run.addRunfiles(&s.analyzer.graph, f.name, runtime); err != nil {
				return err
			}
			act.Inputs = append(act.Inputs, runtime...)
		}
		return nil
	}
	items, err := sequence(tools)
	if err != nil {
		return nil, err
	}
	for tool := range starlark.Elements(items) {
		if err := addTool(tool); err != nil {
			return nil, err
		}
	}
	switch v := executable.(type) {
	case *ruleFile:
		if err := addTool(v); err != nil {
			return nil, err
		}
		name := v.name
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
		return nil, fmt.Errorf("expected executable File or string, got %s", v.Type())
	}
	act.Inputs = unique(act.Inputs)
	if err := act.addArguments(arguments); err != nil {
		return nil, err
	}
	return starlark.None, s.register(&act, outputs)
}

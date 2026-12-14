package build

import (
	"fmt"
	"path"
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
}

func (s *ruleActions) builtins() starlark.Value {
	return record("actions", starlark.StringDict{
		"write":           starlark.NewBuiltin("write", s.text),
		"expand_template": starlark.NewBuiltin("expand_template", s.text),
		"declare_file":    starlark.NewBuiltin("declare_file", s.declareFile),
		"run_shell":       starlark.NewBuiltin("run_shell", s.runShell),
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
	full := s.analyzer.opts.binPrefix() + short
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

func newArgs(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs("args", args, kwargs); err != nil {
		return nil, err
	}
	values := starlark.NewList(nil)
	var obj *starlarkstruct.Struct
	add := func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var value starlark.Value
		if err := starlark.UnpackArgs("add", args, kwargs, "value", &value); err != nil {
			return nil, err
		}
		if f, ok := value.(*ruleFile); ok {
			value = starlark.String(f.name)
		}
		if _, ok := starlark.AsString(value); !ok {
			return nil, fmt.Errorf("expected string or File argument")
		}
		return obj, values.Append(value)
	}
	obj = record("Args", starlark.StringDict{"add": starlark.NewBuiltin("add", add), "values": values})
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
		for v := range arguments.Elements() {
			if arg, ok := starlark.AsString(v); ok {
				act.Args = append(act.Args, arg)
				continue
			}
			obj, ok := v.(*starlarkstruct.Struct)
			if !ok || obj.Constructor() != starlark.String("Args") {
				return nil, fmt.Errorf("expected string or Args")
			}
			items, _ := obj.Attr("values")
			var list stringList
			if err := list.Unpack(items); err != nil {
				return nil, err
			}
			act.Args = append(act.Args, list...)
		}
	}
	return starlark.None, s.register(&act, outputs)
}

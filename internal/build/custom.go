package build

import (
	"fmt"
	"path"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Keep rule implementation functions in analysis only. The reusable graph
// contains ordinary actions with fully resolved, workspace-relative paths.
type customRule struct {
	toolchains stringList
	impl       starlark.Callable
	values     starlark.StringDict
	inputs     map[string]string
	outputs    map[string][]string
}

func record(kind string, fields starlark.StringDict) *starlarkstruct.Struct {
	return starlarkstruct.FromStringDict(starlark.String(kind), fields)
}

var attributes = func() starlark.Value {
	fields := starlark.StringDict{}
	for _, kind := range []string{"label", "string", "string_dict", "output", "output_list"} {
		fields[kind] = starlark.NewBuiltin(kind, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var doc string
			var mandatory, single bool
			var def starlark.Value
			params := []any{"doc?", &doc, "mandatory?", &mandatory}
			if kind == "label" {
				params = append(params, "allow_single_file?", &single)
			}
			if kind != "output" && kind != "output_list" {
				params = append(params, "default?", &def)
			}
			if err := starlark.UnpackArgs("attr."+kind, args, kwargs, params...); err != nil {
				return nil, err
			}
			if kind == "label" && !single {
				return nil, fmt.Errorf("only single-file label attributes are supported")
			}
			if def == nil {
				switch kind {
				case "string":
					def = starlark.String("")
				case "string_dict":
					def = starlark.NewDict(0)
				case "output_list":
					def = starlark.NewList(nil)
				default:
					def = starlark.None
				}
			}
			return record("attribute", starlark.StringDict{"kind": starlark.String(kind), "mandatory": starlark.Bool(mandatory), "default": def}), nil
		})
	}
	return record("attr", fields)
}()

func (p *loader) defineRule(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var impl starlark.Callable
	var attrs *starlark.Dict
	var doc string
	var genfiles bool
	var toolchains stringList
	if err := starlark.UnpackArgs("rule", args, kwargs, "implementation", &impl, "attrs", &attrs, "doc?", &doc, "output_to_genfiles?", &genfiles, "toolchains?", &toolchains); err != nil {
		return nil, err
	}
	// Decode the attribute schema once per rule definition, not per target.
	type field struct {
		name, kind string
		def        starlark.Value
	}
	fields := make([]field, 0, attrs.Len())
	for _, pair := range attrs.Items() {
		name, ok := starlark.AsString(pair[0])
		attr, valid := pair[1].(*starlarkstruct.Struct)
		if !ok || name == "" || !valid || attr.Constructor() != starlark.String("attribute") {
			return nil, fmt.Errorf("invalid rule attribute %s", pair[0])
		}
		kind, _ := attr.Attr("kind")
		f := field{name: name, kind: string(kind.(starlark.String))}
		required, _ := attr.Attr("mandatory")
		if !required.Truth() {
			f.def, _ = attr.Attr("default")
		}
		fields = append(fields, f)
	}
	return starlark.NewBuiltin(impl.Name(), func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) != 0 {
			return nil, fmt.Errorf("rules require named arguments")
		}
		c := &customRule{impl: impl, toolchains: toolchains, values: starlark.StringDict{}, inputs: map[string]string{}, outputs: map[string][]string{}}
		r := &rule{kind: "custom", custom: c, visibility: p.visibility}
		var testonly starlark.Value
		params := []any{"name", &r.name, "visibility??", &r.visibility, "tags?", &r.tags, "testonly?", &testonly}
		values := make([]starlark.Value, len(fields))
		for i, f := range fields {
			values[i] = f.def
			params = append(params, f.name+"??", &values[i])
		}
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
			return nil, err
		}
		for i, f := range fields {
			name := f.name
			val := values[i]
			if val == nil {
				return nil, fmt.Errorf("missing attribute %s", name)
			}
			c.values[name] = val
			if val == starlark.None {
				continue
			}
			switch f.kind {
			case "string_dict":
				dict, ok := val.(*starlark.Dict)
				if !ok {
					return nil, fmt.Errorf("%s must be a dictionary", name)
				}
				for _, item := range dict.Items() {
					if item[0].Type() != "string" || item[1].Type() != "string" {
						return nil, fmt.Errorf("%s must map strings to strings", name)
					}
				}
			case "string", "label":
				text, ok := starlark.AsString(val)
				if !ok {
					return nil, fmt.Errorf("%s must be a string", name)
				}
				if f.kind == "label" {
					c.inputs[name] = text
				}
			case "output", "output_list":
				var names stringList
				if f.kind == "output" {
					text, ok := starlark.AsString(val)
					if !ok {
						return nil, fmt.Errorf("%s must be an output label", name)
					}
					names = stringList{text}
				} else if err := names.Unpack(val); err != nil {
					return nil, err
				}
				c.outputs[name] = make([]string, 0, len(names))
				for _, text := range names {
					out, err := p.a.parseLabel(p.pkg, text)
					if err != nil || out.pkg != p.pkg {
						return nil, fmt.Errorf("invalid output label %q", text)
					}
					c.outputs[name] = append(c.outputs[name], out.name)
					r.outs = append(r.outs, out.name)
				}
			}
		}
		if err := p.add(r.name, r); err != nil {
			return nil, err
		}
		for _, name := range r.outs {
			if err := p.add(name, r); err != nil {
				return nil, err
			}
		}
		return starlark.None, nil
	}), nil
}

type textAction struct {
	Content       string      `json:",omitempty"`
	Substitutions [][2]string `json:",omitempty"`
}

func (a *analyzer) resolveCustom(l label, r *rule) (target, error) {
	c := r.custom
	c.values.Freeze()
	inputs, outputs := starlark.StringDict{}, starlark.StringDict{}
	actions := ruleActions{analyzer: a, owner: l, producers: map[string]*action{}, available: map[*ruleFile]bool{}}
	t := target{producers: actions.producers}
	for _, key := range c.values.Keys() {
		if text, ok := c.inputs[key]; ok {
			dep, err := a.parseLabel(l.pkg, text)
			if err != nil {
				return target{}, err
			}
			t, err := a.resolve(dep, l.pkg)
			if err != nil {
				return target{}, err
			}
			a.materialize(t)
			if len(t.files) != 1 {
				return target{}, fmt.Errorf("%s requires a single input", key)
			}
			f := &ruleFile{t.files[0], shortPath(strings.TrimPrefix(t.files[0], a.opts.binPrefix()))}
			inputs[key] = f
			actions.available[f] = true
		}
		if names, ok := c.outputs[key]; ok {
			var files []starlark.Value
			for _, out := range names {
				f, err := actions.declare(out)
				if err != nil {
					return target{}, err
				}
				files = append(files, f)
			}
			if _, list := c.values[key].(*starlark.List); list {
				outputs[key] = starlark.NewList(files)
			} else {
				outputs[key] = files[0]
			}
		}
	}
	for _, name := range r.outs {
		t.files = append(t.files, a.opts.binPrefix()+path.Join(l.pkg, name))
	}
	c.values["name"] = starlark.String(l.name)
	outputs.Freeze()
	toolchains, err := a.resolveToolchains(l.pkg, c.toolchains)
	if err != nil {
		return target{}, err
	}
	_, pkg := splitRepository(l.pkg)
	ctx := record("ctx", starlark.StringDict{
		"attr": record("attr", c.values), "file": record("file", inputs), "outputs": record("outputs", outputs),
		"label":      record("Label", starlark.StringDict{"name": starlark.String(l.name), "package": starlark.String(pkg)}),
		"toolchains": toolchains,
		"actions":    actions.builtins(),
	})
	result, err := starlark.Call(&starlark.Thread{Name: l.String()}, c.impl, starlark.Tuple{ctx}, nil)
	if err != nil {
		return target{}, err
	}
	for name, producer := range t.producers {
		if producer == nil {
			return target{}, fmt.Errorf("no action produces %s", name)
		}
	}
	if result != starlark.None {
		if list, ok := result.(*starlark.List); ok && list.Len() == 1 {
			result = list.Index(0)
		}
		info, ok := result.(*starlarkstruct.Struct)
		if ok && info.Constructor() == starlark.String("ToolchainInfo") {
			info.Freeze()
			t.toolchain = info
			return t, nil
		}
		if !ok || info.Constructor() != starlark.String("DefaultInfo") {
			return target{}, fmt.Errorf("expected DefaultInfo")
		}
		files, _ := info.Attr("files")
		t.files, err = actions.inputPaths(files.(starlark.Tuple))
		if err != nil {
			return target{}, err
		}
	}
	return t, nil
}

func (s *ruleActions) text(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var output, template *ruleFile
	var executable bool
	var substitutions *starlark.Dict
	act := action{Text: new(textAction)}
	params := []any{}
	if fn.Name() == "write" {
		params = append(params, "output", &output, "content", &act.Text.Content)
	} else {
		params = append(params, "template", &template, "output", &output, "substitutions", &substitutions)
	}
	params = append(params, "is_executable?", &executable)
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	if template != nil {
		if !s.available[template] {
			return nil, fmt.Errorf("undeclared template")
		}
		act.Inputs = []string{template.name}
		for _, pair := range substitutions.Items() {
			k, keyOK := starlark.AsString(pair[0])
			v, valOK := starlark.AsString(pair[1])
			if !keyOK || !valOK {
				return nil, fmt.Errorf("expected string substitutions")
			}
			act.Text.Substitutions = append(act.Text.Substitutions, [2]string{k, v})
		}
	}
	return starlark.None, s.register(&act, starlark.Tuple{output})
}

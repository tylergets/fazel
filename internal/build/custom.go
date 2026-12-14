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
	impl            starlark.Callable
	values          starlark.StringDict
	inputs, outputs map[string]string
}

func record(kind string, fields starlark.StringDict) *starlarkstruct.Struct {
	return starlarkstruct.FromStringDict(starlark.String(kind), fields)
}

var attributes = func() starlark.Value {
	fields := starlark.StringDict{}
	for _, kind := range []string{"label", "string", "string_dict", "output"} {
		fields[kind] = starlark.NewBuiltin(kind, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var doc string
			var mandatory, single bool
			var def starlark.Value
			params := []any{"doc?", &doc, "mandatory?", &mandatory}
			if kind == "label" {
				params = append(params, "allow_single_file?", &single)
			}
			if kind != "output" {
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
	if err := starlark.UnpackArgs("rule", args, kwargs, "implementation", &impl, "attrs", &attrs, "doc?", &doc, "output_to_genfiles?", &genfiles); err != nil {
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
		c := &customRule{impl: impl, values: starlark.StringDict{}, inputs: map[string]string{}, outputs: map[string]string{}}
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
			if val != starlark.None {
				if f.kind == "string_dict" {
					dict, ok := val.(*starlark.Dict)
					if !ok {
						return nil, fmt.Errorf("%s must be a dictionary", name)
					}
					for _, item := range dict.Items() {
						if item[0].Type() != "string" || item[1].Type() != "string" {
							return nil, fmt.Errorf("%s must map strings to strings", name)
						}
					}
				} else {
					text, ok := starlark.AsString(val)
					if !ok {
						return nil, fmt.Errorf("%s must be a string", name)
					}
					switch f.kind {
					case "label":
						c.inputs[name] = text
					case "output":
						out, err := p.a.parseLabel(p.pkg, text)
						if err != nil || out.pkg != p.pkg {
							return nil, fmt.Errorf("invalid output label %q", text)
						}
						c.outputs[name] = out.name
						r.outs = append(r.outs, out.name)
					}
				}
			}
			c.values[name] = val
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
	sourceFiles := map[*starlarkstruct.Struct]string{}
	pending := map[*starlarkstruct.Struct]string{}
	file := func(name string) *starlarkstruct.Struct {
		return record("File", starlark.StringDict{"path": starlark.String(name), "short_path": starlark.String(strings.TrimPrefix(name, a.opts.binPrefix())), "basename": starlark.String(path.Base(name))})
	}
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
			f := file(t.files[0])
			inputs[key] = f
			sourceFiles[f] = t.files[0]
		}
		if out, ok := c.outputs[key]; ok {
			if err := a.checkBoundary(label{l.pkg, out}); err != nil {
				return target{}, err
			}
			name := a.opts.binPrefix() + path.Join(l.pkg, out)
			f := file(name)
			outputs[key] = f
			pending[f] = name
		}
	}
	register := func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var output, template *starlarkstruct.Struct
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
		name, ok := pending[output]
		if !ok {
			return nil, fmt.Errorf("undeclared or duplicate output")
		}
		act.Outputs = []string{name}
		if template != nil {
			src, ok := sourceFiles[template]
			if !ok {
				return nil, fmt.Errorf("undeclared template")
			}
			act.Inputs = []string{src}
			for _, pair := range substitutions.Items() {
				k, keyOK := starlark.AsString(pair[0])
				v, valOK := starlark.AsString(pair[1])
				if !keyOK || !valOK {
					return nil, fmt.Errorf("expected string substitutions")
				}
				act.Text.Substitutions = append(act.Text.Substitutions, [2]string{k, v})
			}
		}
		delete(pending, output)
		a.graph.Actions = append(a.graph.Actions, act)
		return starlark.None, nil
	}
	c.values["name"] = starlark.String(l.name)
	ctx := record("ctx", starlark.StringDict{
		"attr": record("attr", c.values), "file": record("file", inputs), "outputs": record("outputs", outputs),
		"actions": record("actions", starlark.StringDict{"write": starlark.NewBuiltin("write", register), "expand_template": starlark.NewBuiltin("expand_template", register)}),
	})
	result, err := starlark.Call(&starlark.Thread{Name: l.String()}, c.impl, starlark.Tuple{ctx}, nil)
	if err != nil {
		return target{}, err
	}
	if result != starlark.None {
		return target{}, fmt.Errorf("custom providers are unsupported")
	}
	if len(pending) > 0 {
		return target{}, fmt.Errorf("unproduced output in %s", l)
	}
	var t target
	for _, name := range r.outs {
		t.files = append(t.files, a.opts.binPrefix()+path.Join(l.pkg, name))
	}
	return t, nil
}

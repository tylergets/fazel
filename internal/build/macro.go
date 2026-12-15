package build

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Inherited optional attributes arrive as None. When forwarded via **kwargs
// they leave the receiving rule's defaults intact.
func omitNone(kwargs []starlark.Tuple) []starlark.Tuple {
	for i, pair := range kwargs {
		if pair[1] == starlark.None {
			out := append([]starlark.Tuple(nil), kwargs[:i]...)
			for _, rest := range kwargs[i+1:] {
				if rest[1] != starlark.None {
					out = append(out, rest)
				}
			}
			return out
		}
	}
	return kwargs
}

// Macro implementations receive Labels for visibility. Keep the package
// spelling used by the visibility checker for local visibility patterns.
type visibilityList stringList

func (v *visibilityList) Unpack(value starlark.Value) error {
	if err := (*labelList)(v).Unpack(value); err != nil {
		return err
	}
	for i, text := range *v {
		if strings.HasPrefix(text, "@@//") {
			(*v)[i] = text[2:]
		}
	}
	return nil
}

func (p *loader) saveSchema(fn *starlark.Builtin, attrs *starlark.Dict) {
	if p.schemas == nil {
		p.schemas = make(map[*starlark.Builtin]*starlark.Dict)
	}
	p.schemas[fn] = attrs
}

type symbolicMacro struct {
	*starlark.Builtin
	schema *starlark.Dict
}

func (*symbolicMacro) Type() string { return "macro" }

func (p *loader) inheritedAttrs(parent starlark.Value) (*starlark.Dict, error) {
	attrs := starlark.NewDict(0)
	add := func(kind string, names ...string) {
		for _, name := range names {
			fields := starlark.StringDict{
				"kind": starlark.String(kind), "mandatory": starlark.False,
			}
			switch name {
			case "tags", "testonly", "deprecation", "outs", "output_group":
				fields["configurable"] = starlark.False
			}
			attrs.SetKey(starlark.String(name), record("attribute", fields))
		}
	}
	if parent == nil || parent == starlark.None {
		return attrs, nil
	}
	if macro, ok := parent.(*symbolicMacro); ok {
		for _, item := range macro.schema.Items() {
			if name, _ := starlark.AsString(item[0]); !strings.HasPrefix(name, "_") {
				attrs.SetKey(item[0], item[1])
			}
		}
		return attrs, nil
	}
	add("string_list", "tags", "features")
	add("string_dict", "exec_properties")
	add("bool", "testonly")
	add("label_list", "target_compatible_with", "compatible_with", "restricted_to", "aspect_hints")
	add("string", "deprecation")
	if parent == starlark.String("common") {
		return attrs, nil
	}
	fn, ok := parent.(*starlark.Builtin)
	if !ok {
		return nil, fmt.Errorf("macro: expected rule, macro or 'common' for inherit_attrs")
	}
	if schema := p.schemas[fn]; schema != nil {
		for _, item := range schema.Items() {
			if name, _ := starlark.AsString(item[0]); !strings.HasPrefix(name, "_") {
				attrs.SetKey(item[0], item[1])
			}
		}
		return attrs, nil
	}
	switch fn.Name() {
	case "filegroup":
		add("label_list", "srcs", "data")
		add("string", "output_group")
	case "genrule":
		add("label_list", "srcs", "tools", "toolchains")
		add("string_list", "outs")
		add("string", "cmd", "cmd_bash", "cmd_bat", "message")
		add("bool", "executable", "output_to_bindir")
	case "alias":
		add("label", "actual")
	default:
		return nil, fmt.Errorf("macro: unsupported inherit_attrs from %s", fn.Name())
	}
	return attrs, nil
}

func (p *loader) defineMacro(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var impl starlark.Callable
	var doc string
	var parent starlark.Value
	var finalizer bool
	attrs := starlark.NewDict(0)
	if err := starlark.UnpackArgs("macro", args, kwargs, "implementation", &impl, "attrs??", &attrs,
		"doc?", &doc, "inherit_attrs?", &parent, "finalizer?", &finalizer); err != nil {
		return nil, err
	}
	if finalizer {
		return nil, fmt.Errorf("macro finalizers are unsupported")
	}
	schema, err := p.inheritedAttrs(parent)
	if err != nil {
		return nil, err
	}
	for _, item := range attrs.Items() {
		name, ok := starlark.AsString(item[0])
		if !ok || name == "" || name == "name" || name == "visibility" {
			return nil, fmt.Errorf("invalid macro attribute %s", item[0])
		}
		if item[1] == starlark.None {
			schema.Delete(item[0])
			continue
		}
		attr, ok := item[1].(*starlarkstruct.Struct)
		if !ok || attr.Constructor() != starlark.String("attribute") {
			return nil, fmt.Errorf("expected an attribute for %s", name)
		}
		schema.SetKey(item[0], attr)
	}
	schema.Freeze()
	items := schema.Items()
	macro := starlark.NewBuiltin(impl.Name(), func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		p, err := buildCaller(thread, fn)
		if err != nil {
			return nil, err
		}
		var name string
		var visibility *starlark.List
		values := make([]starlark.Value, schema.Len())
		params := []any{"name", &name, "visibility??", &visibility}
		for i, item := range items {
			k, _ := starlark.AsString(item[0])
			if !strings.HasPrefix(k, "_") {
				params = append(params, k+"??", &values[i])
			}
		}
		if len(args) != 0 {
			return nil, fmt.Errorf("%s requires named arguments", fn.Name())
		}
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
			return nil, err
		}
		vis, err := p.macroVisibility(visibility)
		if err != nil {
			return nil, err
		}
		call := []starlark.Tuple{{starlark.String("name"), starlark.String(name)}, {starlark.String("visibility"), vis}}
		for i, item := range items {
			k, _ := starlark.AsString(item[0])
			attr := item[1].(*starlarkstruct.Struct)
			value := values[i]
			from := p.pkg
			if value == nil {
				required, _ := attr.Attr("mandatory")
				if required.Truth() {
					return nil, fmt.Errorf("%s: missing attribute %s", fn.Name(), k)
				}
				value = starlark.None
				if _, own, _ := attrs.Get(item[0]); own {
					value, _ = attr.Attr("default")
					if origin, _ := attr.Attr("default_package"); origin != nil {
						from, _ = starlark.AsString(origin)
					}
				}
			}
			configurable, _ := attr.Attr("configurable")
			if _, selected := value.(*selectExpr); selected {
				if configurable == starlark.False {
					return nil, fmt.Errorf("%s: %s is not configurable", fn.Name(), k)
				}
			} else if value != starlark.None {
				value, err = p.a.typedAttribute(from, fn.Name(), k, attr, value)
				if err != nil {
					return nil, err
				}
				if configurable != starlark.False {
					choices := starlark.NewDict(1)
					choices.SetKey(starlark.String("//conditions:default"), value)
					value = &selectExpr{Struct: record("select", nil), choices: choices}
				}
			}
			call = append(call, starlark.Tuple{item[0], value})
		}
		result, err := starlark.Call(thread, impl, nil, call)
		if err == nil && result != starlark.None {
			return nil, fmt.Errorf("%s: macro implementation must return None", fn.Name())
		}
		return result, err
	})
	return &symbolicMacro{macro, schema}, nil
}

func (p *loader) macroVisibility(v *starlark.List) (*starlark.List, error) {
	var names labelList
	if v == nil {
		names = labelList(p.visibility)
	} else if err := names.Unpack(v); err != nil {
		return nil, err
	}
	caller := label{p.pkg, "__pkg__"}
	labels := []starlark.Value{labelValue{caller}}
	for _, text := range names {
		l, err := p.a.parseLabelMode(p.pkg, text, true)
		if err != nil {
			return nil, err
		}
		_, pkg := splitRepository(l.pkg)
		if pkg == "visibility" && l.name == "public" {
			return starlark.NewList([]starlark.Value{labelValue{label{"visibility", "public"}}}), nil
		}
		if l != caller && !(pkg == "visibility" && l.name == "private") {
			labels = append(labels, labelValue{l})
		}
	}
	return starlark.NewList(labels), nil
}

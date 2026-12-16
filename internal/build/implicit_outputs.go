package build

import (
	"cmp"
	"fmt"
	"path"
	"strings"

	"go.starlark.net/starlark"
)

func outputTemplates(outputs, attrs *starlark.Dict) ([][2]string, error) {
	if outputs == nil {
		return nil, nil
	}
	templates := make([][2]string, 0, outputs.Len())
	for k, v := range outputs.Entries() {
		key, validKey := starlark.AsString(k)
		template, valid := starlark.AsString(v)
		if !validKey || !valid {
			return nil, fmt.Errorf("implicit outputs must map strings to strings")
		}
		if _, exists, _ := attrs.Get(k); exists {
			return nil, fmt.Errorf("implicit output %q conflicts with an attribute", key)
		}
		templates = append(templates, [2]string{key, template})
	}
	return templates, nil
}

// Implicit outputs must be indexed at package load, before configuration
// or dependency analysis. Coerce only the attributes a callback or template
// reads, so unrelated selects and optional repositories stay lazy.
type outputAttrs struct {
	p      *loader
	r      *rule
	fields []ruleField
	values []starlark.Value
}

func (a outputAttrs) get(name string) (starlark.Value, bool, error) {
	switch name {
	case "name":
		return starlark.String(a.r.name), false, nil
	case "tags":
		return a.r.tagList(), false, nil
	}
	for i, f := range a.fields {
		if f.name != name {
			continue
		}
		v := cmp.Or(a.values[i], f.def)
		if expr, ok := v.(*selectExpr); ok {
			// Bazel 9 folds a lone default branch during loading.
			if expr.choices == nil || expr.choices.Len() != 1 || !strings.HasPrefix(a.p.a.bazelVersion, "9.") {
				break
			}
			v, _, _ = expr.choices.Get(starlark.String("//conditions:default"))
			if v == starlark.None {
				v = f.def
			}
		}
		if v == nil || f.compute != nil {
			break
		}
		kind := f.kind
		output := kind == "output" || kind == "output_list"
		if output {
			kind = "label" + strings.TrimPrefix(kind, "output")
		}
		value, err := a.p.a.coerceAttribute(a.p.pkg, "outputs", name, starlark.String(kind), v, "")
		return value, output, err
	}
	return nil, false, fmt.Errorf("outputs: attribute %q is unavailable or uses a select()", name)
}

func (a outputAttrs) declare(thread *starlark.Thread, callback *starlark.Function, attrs *starlark.Dict, templates [][2]string) error {
	if callback != nil {
		args := make(starlark.Tuple, callback.NumParams())
		for i := range args {
			name, _ := callback.Param(i)
			v, _, err := a.get(name)
			if err != nil {
				return err
			}
			// The callback sees immutable attributes. Coercion creates a
			// fresh dictionary but can reuse lists owned by a calling macro.
			switch x := v.(type) {
			case *starlark.List:
				v = x.Slice(0, x.Len(), 1)
			case *starlark.Dict:
				for _, pair := range x.Items() {
					if list, ok := pair[1].(*starlark.List); ok {
						if err := x.SetKey(pair[0], list.Slice(0, list.Len(), 1)); err != nil {
							return err
						}
					}
				}
			}
			v.Freeze()
			args[i] = v
		}
		result, err := starlark.Call(thread, callback, args, nil)
		if err != nil {
			return err
		}
		outputs, ok := result.(*starlark.Dict)
		if !ok {
			return fmt.Errorf("implicit outputs function must return a dict, got %s", result.Type())
		}
		templates, err = outputTemplates(outputs, attrs)
		if err != nil {
			return err
		}
	}
	for _, pair := range templates {
		key, template := pair[0], pair[1]
		name, err := a.expand(template)
		if err != nil {
			return fmt.Errorf("implicit output %q: %w", key, err)
		}
		if err := a.r.bindAttr(a.p, &ruleField{name: key, kind: "output"}, starlark.String(name)); err != nil {
			return err
		}
		delete(a.r.custom.values, key) // implicit outputs appear only in ctx.outputs
	}
	return nil
}

func (a outputAttrs) expand(template string) (string, error) {
	var out strings.Builder
	for {
		before, rest, ok := strings.Cut(template, "%{")
		key, after, closed := strings.Cut(rest, "}")
		if !ok || !closed {
			out.WriteString(template)
			return out.String(), nil
		}
		out.WriteString(before)
		template = after
		switch key {
		case "name":
			out.WriteString(a.r.name)
		case "dirname":
			dir, _ := path.Split(a.r.name)
			out.WriteString(dir)
		case "basename":
			out.WriteString(path.Base(a.r.name))
		default:
			v, output, err := a.get(key)
			if err != nil {
				return "", err
			}
			value, err := outputPlaceholder(key, v, output)
			if err != nil {
				return "", err
			}
			out.WriteString(value)
		}
	}
}

// Each output field must resolve to one distinct filename. Source labels
// lose the extension; output labels keep it.
func outputPlaceholder(key string, v starlark.Value, output bool) (string, error) {
	var values starlark.Iterable = starlark.Tuple{v}
	if list, ok := v.(*starlark.List); ok {
		values = list
	}
	var value string
	found := false
	for item := range starlark.Elements(values) {
		var text string
		switch x := item.(type) {
		case labelValue:
			text = x.name
			if !output {
				text = strings.TrimSuffix(text, path.Ext(text))
			}
		case starlark.String:
			text = string(x)
		default:
			return "", fmt.Errorf("unsupported placeholder %q of type %s", key, item.Type())
		}
		if found && value != text {
			return "", fmt.Errorf("multiple values for placeholder %q", key)
		}
		value, found = text, true
	}
	if !found {
		return "", fmt.Errorf("empty placeholder %q", key)
	}
	return value, nil
}

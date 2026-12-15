package build

import (
	"fmt"

	"go.starlark.net/starlark"
)

// Template substitutions consume ordinary depset elements, not expanded
// directory members. As with Args, snapshot the mapped strings at analysis
// time so the graph doesn't retain callbacks or the interpreter.
type templateDict struct {
	entries [][2]string
	frozen  bool
}

func newTemplateDict(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs); err != nil {
		return nil, err
	}
	return new(templateDict), nil
}

func (*templateDict) Type() string { return "TemplateDict" }
func (*templateDict) String() string {
	return "<unknown object com.google.devtools.build.lib.analysis.starlark.TemplateDict>"
}
func (*templateDict) Truth() starlark.Bool { return true }
func (d *templateDict) Freeze()            { d.frozen = true }
func (*templateDict) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: TemplateDict")
}
func (*templateDict) AttrNames() []string { return []string{"add", "add_joined"} }
func (d *templateDict) Attr(name string) (starlark.Value, error) {
	if name == "add" || name == "add_joined" {
		return starlark.NewBuiltin(name, d.add), nil
	}
	return nil, nil
}

func (d *templateDict) add(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if d.frozen {
		return nil, fmt.Errorf("cannot modify frozen TemplateDict")
	}
	var key, value string
	if fn.Name() == "add" {
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "key", &key, "value", &value); err != nil {
			return nil, err
		}
	} else {
		var items *fileSet
		var mapper starlark.Callable
		var allowClosure bool
		var group argGroup
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "key", &key, "values", &items,
			"join_with", &group.Join, "map_each", &mapper, "format_joined??", &group.Joined,
			"uniquify?", &group.Uniquify, "allow_closure?", &allowClosure); err != nil {
			return nil, err
		}
		if callback, ok := mapper.(*starlark.Function); ok && !allowClosure && callback.Position().Col != 1 {
			return nil, fmt.Errorf("map_each requires a top-level function or allow_closure=True")
		}
		var mapped []string
		for _, item := range items.flatten() {
			var err error
			mapped, err = appendMapped(mapped, thread, mapper, item, directoryExpander)
			if err != nil {
				return nil, err
			}
		}
		value = group.appendTo(nil, mapped)[0]
	}
	d.entries = append(d.entries, [2]string{key, value})
	return d, nil
}

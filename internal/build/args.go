package build

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
)

// An explicitly empty flag or separator is different from an omitted one.
type optionalArg []string

func (a *optionalArg) Unpack(v starlark.Value) error {
	s, ok := starlark.AsString(v)
	if !ok {
		return fmt.Errorf("expected string, got %s", v.Type())
	}
	*a = optionalArg{s}
	return nil
}

// Bazel accepts exactly one %s and any number of escaped percent signs.
type argFormat [2]string

func (f *argFormat) Unpack(v starlark.Value) error {
	s, ok := starlark.AsString(v)
	if !ok {
		return fmt.Errorf("expected format string, got %s", v.Type())
	}
	part := 0
	for {
		text, rest, found := strings.Cut(s, "%")
		f[part] += text
		if !found {
			if part == 1 {
				return nil
			}
			break
		}
		if strings.HasPrefix(rest, "%") {
			f[part] += "%"
		} else if part == 0 && strings.HasPrefix(rest, "s") {
			part++
		} else {
			break
		}
		s = rest[1:]
	}
	return fmt.Errorf("invalid argument format %s: expected one %%s", v)
}

type argGroup struct {
	Flag, Before, Terminate, Join optionalArg
	Each, Joined                  argFormat
	OmitEmpty, Uniquify           bool
}

func (g *argGroup) appendTo(dst, values []string) []string {
	if len(values) == 0 && g.OmitEmpty {
		return dst
	}
	if g.Uniquify {
		values = unique(values)
	}
	dst = append(dst, g.Flag...)
	if g.Each != (argFormat{}) {
		for i, value := range values {
			values[i] = g.Each[0] + value + g.Each[1]
		}
	}
	if g.Join != nil {
		return append(dst, g.Joined[0]+strings.Join(values, g.Join[0])+g.Joined[1])
	}
	for _, value := range values {
		dst = append(dst, g.Before...)
		dst = append(dst, value)
	}
	return append(dst, g.Terminate...)
}

type commandArgs struct {
	frozen bool
	values []string
}

func (*commandArgs) Type() string         { return "Args" }
func (*commandArgs) String() string       { return "<args>" }
func (*commandArgs) Truth() starlark.Bool { return true }
func (a *commandArgs) Freeze()            { a.frozen = true }
func (*commandArgs) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: Args")
}
func (*commandArgs) AttrNames() []string { return []string{"add", "add_all", "add_joined"} }
func (a *commandArgs) Attr(name string) (starlark.Value, error) {
	switch name {
	case "add", "add_all", "add_joined":
		return starlark.NewBuiltin(name, a.add), nil
	}
	return nil, nil
}

func newArgs(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs("args", args, kwargs); err != nil {
		return nil, err
	}
	return new(commandArgs), nil
}

func (a *commandArgs) add(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if a.frozen {
		return nil, fmt.Errorf("cannot modify frozen Args")
	}
	var first, second starlark.Value
	var mapper starlark.Callable
	g := argGroup{OmitEmpty: true}
	expand := true
	params := []any{"arg_name_or_value", &first, "value?", &second}
	if fn.Name() == "add" {
		params = append(params, "format??", &g.Each)
	} else {
		params[0], params[2] = "arg_name_or_values", "values?"
		params = append(params, "expand_directories?", &expand, "map_each??", &mapper, "format_each??", &g.Each,
			"omit_if_empty?", &g.OmitEmpty, "uniquify?", &g.Uniquify)
		if fn.Name() == "add_joined" {
			params = append(params, "join_with?", &g.Join, "format_joined??", &g.Joined)
		} else {
			params = append(params, "before_each??", &g.Before, "terminate_with??", &g.Terminate)
		}
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	if fn.Name() == "add_joined" && g.Join == nil {
		return nil, fmt.Errorf("add_joined requires join_with")
	}
	if second != nil {
		if err := g.Flag.Unpack(first); err != nil {
			return nil, err
		}
		first = second
	}
	var items starlark.Iterable = starlark.Tuple{first}
	if fn.Name() != "add" {
		var err error
		items, err = sequence(first)
		if err != nil {
			return nil, err
		}
	}
	var values []string
	for value := range starlark.Elements(items) {
		f, file := value.(*ruleFile)
		if file && f.directory && expand {
			return nil, fmt.Errorf("directory arguments require expand_directories=False")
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
				var mappedItems stringList
				if err := mappedItems.Unpack(list); err != nil {
					return nil, err
				}
				values = append(values, mappedItems...)
				continue
			}
			value = mapped
		} else if file {
			values = append(values, f.name)
			continue
		}
		text, ok := starlark.AsString(value)
		if !ok {
			if mapper != nil {
				return nil, fmt.Errorf("map_each must return a string, list of strings or None, got %s", value.Type())
			}
			return nil, fmt.Errorf("expected string or File argument")
		}
		values = append(values, text)
	}
	a.values = g.appendTo(a.values, values)
	return a, nil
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
		obj, ok := v.(*commandArgs)
		if !ok {
			return fmt.Errorf("expected string or Args")
		}
		act.Args = append(act.Args, obj.values...)
	}
	return nil
}

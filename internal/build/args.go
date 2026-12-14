package build

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	frozen     bool
	values     []string
	expansions []treeArgs
}

// Only groups with generated directory inputs need to survive analysis.
// At counts ordinary arguments preceding the group; successive groups can
// share the same insertion point. Trees indexes File values, not strings
// that happen to spell the same path.
type treeArgs struct {
	argGroup
	At     int
	Values []string
	Trees  []int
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
	var trees []int
	for value := range starlark.Elements(items) {
		f, file := value.(*ruleFile)
		if file && f.directory && expand {
			if fn.Name() == "add" || mapper != nil {
				return nil, fmt.Errorf("directory expansion requires add_all or add_joined without map_each")
			}
			trees = append(trees, len(values))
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
	if len(trees) == 0 {
		a.values = g.appendTo(a.values, values)
	} else {
		a.expansions = append(a.expansions, treeArgs{g, len(a.values), values, trees})
	}
	return a, nil
}

func (act *action) addArguments(arguments *starlark.List) error {
	if arguments == nil {
		return nil
	}
	var inputs map[string]bool
	for v := range arguments.Elements() {
		if arg, ok := starlark.AsString(v); ok {
			act.Args = append(act.Args, arg)
			continue
		}
		obj, ok := v.(*commandArgs)
		if !ok {
			return fmt.Errorf("expected string or Args")
		}
		for _, group := range obj.expansions {
			if inputs == nil {
				inputs = make(map[string]bool, len(act.Inputs))
				for _, name := range act.Inputs {
					inputs[name] = true
				}
			}
			for _, i := range group.Trees {
				if !inputs[group.Values[i]] {
					return fmt.Errorf("expanded directory %s is not an action input", group.Values[i])
				}
			}
			group.At += len(act.Args)
			if act.Run == nil {
				// Preserve the plain run_shell environment.
				act.Run = &runAction{DefaultEnv: true, Env: []string{"LC_ALL=C"}}
			}
			act.Run.Expansions = append(act.Run.Expansions, group)
		}
		act.Args = append(act.Args, obj.values...)
	}
	return nil
}

// Run only on a cache miss, after input verification and staging. The
// action key includes the expansion recipe and the input tree digests.
func (act *action) expandArgs(dir string) ([]string, error) {
	var args []string
	next := 0
	members := make(map[string][]string)
	for _, group := range act.Run.Expansions {
		args = append(args, act.Args[next:group.At]...)
		next = group.At
		var values []string
		start := 0
		for _, i := range group.Trees {
			values = append(values, group.Values[start:i]...)
			start = i + 1
			tree := group.Values[i]
			files, ok := members[tree]
			if !ok {
				err := fs.WalkDir(os.DirFS(filepath.Join(dir, tree)), ".", func(name string, d fs.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						files = append(files, tree+"/"+name)
					}
					return err
				})
				if err != nil {
					return nil, fmt.Errorf("expanding %s: %w", tree, err)
				}
				// Bazel sorts complete exec paths, not directory entries.
				slices.Sort(files)
				members[tree] = files
			}
			values = append(values, files...)
		}
		values = append(values, group.Values[start:]...)
		args = group.appendTo(args, values)
	}
	return append(args, act.Args[next:]...), nil
}

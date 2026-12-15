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
	frozen bool
	argChunk
	// set_param_file_format can follow the add calls. Remember which
	// ranges would collapse to a single flag_per_line argument.
	groups [][2]int
}

type argChunk struct {
	At         int
	Values     []string
	Expansions []treeArgs `json:",omitempty"`
	Format     string     `json:",omitempty"`
	Param      *paramFile `json:",omitempty"`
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
	Mapper *treeMapper `json:",omitempty"`
}

func (*commandArgs) Type() string         { return "Args" }
func (*commandArgs) String() string       { return "<args>" }
func (*commandArgs) Truth() starlark.Bool { return true }
func (a *commandArgs) Freeze()            { a.frozen = true }
func (*commandArgs) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: Args")
}
func (*commandArgs) AttrNames() []string {
	return []string{"add", "add_all", "add_joined", "set_param_file_format", "use_param_file"}
}
func (a *commandArgs) Attr(name string) (starlark.Value, error) {
	switch name {
	case "add", "add_all", "add_joined":
		return starlark.NewBuiltin(name, a.add), nil
	case "set_param_file_format", "use_param_file":
		return starlark.NewBuiltin(name, a.configureParamFile), nil
	}
	return nil, nil
}

func newArgs(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs("args", args, kwargs); err != nil {
		return nil, err
	}
	return new(commandArgs), nil
}

var directoryExpander = newDirectoryExpander(nil, nil)

func newDirectoryExpander(tree *ruleFile, members []string) starlark.Value {
	expand := starlark.NewBuiltin("expand", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var file *ruleFile
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "file", &file); err != nil {
			return nil, err
		}
		if !file.directory {
			return starlark.NewList([]starlark.Value{file}), nil
		}
		if file != tree {
			return nil, fmt.Errorf("map_each cannot expand generated directory %s", file)
		}
		items := make([]starlark.Value, len(members))
		for i, name := range members {
			items[i] = tree.member(name)
		}
		return starlark.NewList(items), nil
	})
	return record("DirectoryExpander", starlark.StringDict{"expand": expand})
}

func appendMapped(values []string, thread *starlark.Thread, mapper starlark.Callable, value, expander starlark.Value) ([]string, error) {
	params := starlark.Tuple{value}
	if fn, ok := mapper.(*starlark.Function); ok && fn.NumParams() >= 2 {
		params = append(params, expander)
	}
	mapped, err := starlark.Call(thread, mapper, params, nil)
	if err != nil {
		return nil, err
	}
	if mapped == starlark.None {
		return values, nil
	}
	if text, ok := starlark.AsString(mapped); ok {
		return append(values, text), nil
	}
	if list, ok := mapped.(*starlark.List); ok {
		var items stringList
		if err := items.Unpack(list); err != nil {
			return nil, err
		}
		return append(values, items...), nil
	}
	return nil, fmt.Errorf("map_each must return a string, list of strings or None, got %s", mapped.Type())
}

// Args renders labels for the main repository's command line. Unlike
// str(Label), this uses the apparent name when the root imports the repo.
func (a *analyzer) argumentLabel(v labelValue) (string, error) {
	repo, pkg := splitRepository(v.pkg)
	if repo == "" {
		return v.label.String(), nil
	}
	l := label{pkg, v.name}
	if repo == "bazel_tools" {
		return "@bazel_tools" + l.String(), nil
	}
	r, err := a.resolver()
	if err != nil {
		return "", err
	}
	var alias string
	for name, imp := range r.imports[""] {
		if imp.ext == nil && imp.name == repo && (alias == "" || name < alias) {
			alias = name
		}
	}
	if alias == "" {
		return v.String(), nil
	}
	return "@" + alias + l.String(), nil
}

func (a *commandArgs) add(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if a.frozen {
		return nil, fmt.Errorf("cannot modify frozen Args")
	}
	var first, second starlark.Value
	var mapper starlark.Callable
	var allowClosure bool
	g := argGroup{OmitEmpty: true}
	expand := true
	params := []any{"arg_name_or_value", &first, "value?", &second}
	if fn.Name() == "add" {
		params = append(params, "format??", &g.Each)
	} else {
		params[0], params[2] = "arg_name_or_values", "values?"
		params = append(params, "expand_directories?", &expand, "map_each??", &mapper, "allow_closure?", &allowClosure, "format_each??", &g.Each,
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
	var deferred *treeMapper
	callback, _ := mapper.(*starlark.Function)
	// Ordinary map_each values are evaluated now, so captures don't need
	// to survive graph serialization. Tree expansion still needs a
	// reconstructible top-level callback.
	if callback != nil && !allowClosure && callback.Position().Col != 1 {
		return nil, fmt.Errorf("map_each requires a top-level function or allow_closure=True")
	}
	for value := range starlark.Elements(items) {
		f, file := value.(*ruleFile)
		if file && f.directory && (expand || callback != nil && callback.NumParams() >= 2) {
			if fn.Name() == "add" {
				return nil, fmt.Errorf("directory expansion requires add_all or add_joined")
			}
			if mapper != nil {
				if callback == nil {
					return nil, fmt.Errorf("tree map_each requires a Starlark function")
				}
				if deferred == nil {
					var err error
					deferred, err = thread.Local("analyzer").(*analyzer).treeMapper(callback, !expand)
					if err != nil {
						return nil, err
					}
				}
				deferred.Trees = append(deferred.Trees, mappedTree{f.short, f.owner.pkg, f.owner.name})
			}
			trees = append(trees, len(values))
			values = append(values, f.name)
			continue
		}
		if mapper != nil {
			var err error
			values, err = appendMapped(values, thread, mapper, value, directoryExpander)
			if err != nil {
				return nil, err
			}
			continue
		}
		if file {
			values = append(values, f.name)
			continue
		}
		switch v := value.(type) {
		case starlark.String:
			values = append(values, string(v))
		case labelValue:
			text, err := thread.Local("analyzer").(*analyzer).argumentLabel(v)
			if err != nil {
				return nil, err
			}
			values = append(values, text)
		case starlark.Bool:
			values = append(values, strings.ToLower(v.String()))
		case starlark.Int, starlark.NoneType:
			values = append(values, v.String())
		default:
			return nil, fmt.Errorf("unsupported %s argument", v.Type())
		}
	}
	if len(trees) == 0 {
		start := len(a.Values)
		a.Values = g.appendTo(a.Values, values)
		if len(a.Values)-start > 1 && (a.Format == "" || a.Format == "flag_per_line") {
			a.groups = append(a.groups, [2]int{start, len(a.Values)})
		}
	} else {
		a.Expansions = append(a.Expansions, treeArgs{g, len(a.Values), values, trees, deferred})
	}
	return a, nil
}

func (act *action) addArguments(arguments *starlark.List) error {
	if arguments == nil {
		return nil
	}
	var inputs map[string]bool
	chunks := 1 // executable and its fixed arguments
	var inStrings, maySpill bool
	for v := range arguments.Elements() {
		if arg, ok := starlark.AsString(v); ok {
			if !inStrings {
				chunks++
				inStrings = true
			}
			act.Args = append(act.Args, arg)
			continue
		}
		obj, ok := v.(*commandArgs)
		if !ok {
			return fmt.Errorf("expected string or Args")
		}
		chunks++
		inStrings = false
		for _, group := range obj.Expansions {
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
		}
		chunk := obj.snapshot()
		if chunk.Param == nil && len(chunk.Expansions) == 0 {
			act.Args = append(act.Args, chunk.Values...)
			continue
		}
		if act.Run == nil {
			// Preserve the plain run_shell environment.
			act.Run = &runAction{DefaultEnv: true, Env: []string{"LC_ALL=C"}}
		}
		chunk.At = len(act.Args)
		act.Run.Deferred = append(act.Run.Deferred, chunk)
		maySpill = maySpill || chunk.Param != nil && !chunk.Param.Always
	}
	if maySpill {
		// Bazel reserves space for a parameter file reference per command
		// line, including each contiguous run of literal arguments.
		act.Run.ParamLimit = 32768 - 512*chunks
	}
	return nil
}

func (c *argChunk) expand(dir string, members map[string][]string) ([]string, error) {
	if len(c.Expansions) == 0 {
		return c.Values, nil
	}
	var args []string
	next := 0
	for _, group := range c.Expansions {
		if group.At < next || group.At > len(c.Values) {
			return nil, fmt.Errorf("invalid directory argument offset")
		}
		args = append(args, c.Values[next:group.At]...)
		next = group.At
		var values []string
		var thread *starlark.Thread
		var mapper *starlark.Function
		if group.Mapper != nil {
			if len(group.Mapper.Trees) != len(group.Trees) {
				return nil, fmt.Errorf("invalid tree map_each owners")
			}
			thread = &starlark.Thread{Name: "map_each"}
			var err error
			mapper, err = group.Mapper.function(thread)
			if err != nil {
				return nil, err
			}
		}
		start := 0
		for index, i := range group.Trees {
			if i < start || i >= len(group.Values) {
				return nil, fmt.Errorf("invalid directory argument index")
			}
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
			if mapper == nil {
				values = append(values, files...)
				continue
			}
			meta := group.Mapper.Trees[index]
			parent := &ruleFile{name: tree, short: meta.Short, owner: label{meta.Package, meta.Owner}, directory: true}
			var err error
			if group.Mapper.Manual {
				values, err = appendMapped(values, thread, mapper, parent, newDirectoryExpander(parent, files))
			} else {
				for _, name := range files {
					values, err = appendMapped(values, thread, mapper, parent.member(name), directoryExpander)
					if err != nil {
						break
					}
				}
			}
			if err != nil {
				return nil, fmt.Errorf("map_each for %s: %w", tree, err)
			}
		}
		values = append(values, group.Values[start:]...)
		if c.Format == "flag_per_line" {
			args = append(args, flagLine(group.appendTo(nil, values))...)
		} else {
			args = group.appendTo(args, values)
		}
	}
	return append(args, c.Values[next:]...), nil
}

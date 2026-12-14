package build

import (
	"fmt"
	"slices"

	"go.starlark.net/starlark"
)

// Keep transitive sets as a DAG. A library forwarding its dependencies
// through a provider should not copy the entire closure at each level.
type fileSet struct {
	direct     starlark.Tuple
	transitive []*fileSet
	flat       starlark.Tuple
}

func (*fileSet) Type() string           { return "depset" }
func (*fileSet) String() string         { return "depset(...)" }
func (*fileSet) Freeze()                {}
func (*fileSet) Hash() (uint32, error)  { return 0, fmt.Errorf("unhashable: depset") }
func (s *fileSet) Truth() starlark.Bool { return len(s.direct)+len(s.transitive) != 0 }
func (*fileSet) AttrNames() []string    { return []string{"to_list"} }
func (s *fileSet) Attr(name string) (starlark.Value, error) {
	if name != "to_list" {
		return nil, nil
	}
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if err := starlark.UnpackArgs(name, args, kwargs); err != nil {
			return nil, err
		}
		return starlark.NewList(slices.Clone(s.flatten())), nil
	}), nil
}

func newFileSet(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var direct, transitive starlark.Iterable
	var order string
	if err := starlark.UnpackArgs("depset", args, kwargs, "direct??", &direct, "order?", &order, "transitive??", &transitive); err != nil {
		return nil, err
	}
	if order != "" && order != "default" && order != "postorder" {
		return nil, fmt.Errorf("unsupported depset order %q", order)
	}
	set := new(fileSet)
	if direct != nil {
		for item := range starlark.Elements(direct) {
			if _, ok := item.(*ruleFile); !ok {
				return nil, fmt.Errorf("only file depsets are supported")
			}
			set.direct = append(set.direct, item)
		}
	}
	if transitive != nil {
		for item := range starlark.Elements(transitive) {
			child, ok := item.(*fileSet)
			if !ok {
				return nil, fmt.Errorf("expected transitive file depset")
			}
			if child.Truth() {
				set.transitive = append(set.transitive, child)
			}
		}
	}
	return set, nil
}

func (s *fileSet) appendNames(names []string) []string {
	for _, item := range s.flatten() {
		names = append(names, item.(*ruleFile).name)
	}
	return names
}

func (s *fileSet) flatten() starlark.Tuple {
	if s.flat != nil {
		return s.flat
	}
	if len(s.transitive) == 0 && len(s.direct) < 2 {
		return s.direct
	}
	visited := make(map[*fileSet]bool)
	seen := make(map[string]bool)
	var visit func(*fileSet)
	visit = func(node *fileSet) {
		if visited[node] {
			return
		}
		visited[node] = true
		for _, child := range node.transitive {
			visit(child)
		}
		for _, item := range node.direct {
			name := item.(*ruleFile).name
			if !seen[name] {
				s.flat = append(s.flat, item)
				seen[name] = true
			}
		}
	}
	visit(s)
	return s.flat
}

// Most provider consumers never read ctx.files.deps. Resolve each attribute
// only on access, preserving label order and the file order of each target.
type fileAttributes map[string][]*fileSet

func (fileAttributes) Type() string          { return "ctx.files" }
func (fileAttributes) String() string        { return "ctx.files" }
func (fileAttributes) Freeze()               {}
func (fileAttributes) Truth() starlark.Bool  { return true }
func (fileAttributes) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: ctx.files") }
func (a fileAttributes) AttrNames() []string {
	var names []string
	for name := range a {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
func (a fileAttributes) Attr(name string) (starlark.Value, error) {
	sets, ok := a[name]
	if !ok {
		return nil, nil
	}
	var items []starlark.Value
	for _, set := range sets {
		items = append(items, set.flatten()...)
	}
	list := starlark.NewList(items)
	list.Freeze()
	return list, nil
}

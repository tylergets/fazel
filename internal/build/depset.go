package build

import (
	"fmt"
	"slices"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Keep transitive sets as a DAG. A library forwarding its dependencies
// through a provider should not copy the entire closure at each level.
type fileSet struct {
	direct      starlark.Tuple
	transitive  []*fileSet
	flat        starlark.Tuple
	elementType string // empty for files; otherwise a builtin type or provider key
	order       string // empty for default, compatible with any traversal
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
	if order == "default" {
		order = ""
	}
	if order != "" && order != "postorder" && order != "preorder" && order != "topological" {
		return nil, fmt.Errorf("unsupported depset order %q", order)
	}
	set := &fileSet{order: order}
	accept := func(kind string) error {
		if set.Truth() && set.elementType != kind {
			return fmt.Errorf("depset elements must have the same type")
		}
		set.elementType = kind
		return nil
	}
	if direct != nil {
		for item := range starlark.Elements(direct) {
			var kind string
			switch v := item.(type) {
			case *ruleFile:
			case *symlinkEntry:
				kind = v.Type()
			case starlark.String:
				kind = "string"
			case providerInstance:
				p, ok := v.Constructor().(*provider)
				if !ok || p.key == "" {
					return nil, fmt.Errorf("expected exported provider in depset")
				}
				kind = p.key
			default:
				return nil, fmt.Errorf("expected File, string or provider in depset, got %s", item.Type())
			}
			if err := accept(kind); err != nil {
				return nil, err
			}
			set.direct = append(set.direct, item)
		}
	}
	if transitive != nil {
		for item := range starlark.Elements(transitive) {
			child, ok := item.(*fileSet)
			if !ok {
				return nil, fmt.Errorf("expected transitive depset")
			}
			if child.Truth() {
				if order != "" && child.order != "" && order != child.order {
					return nil, fmt.Errorf("incompatible depset orders: %s and %s", order, child.order)
				}
				if err := accept(child.elementType); err != nil {
					return nil, err
				}
				set.transitive = append(set.transitive, child)
			}
		}
	}
	if order == "topological" {
		// Bazel stores link-order nodes in reverse postorder. Deduplicate
		// siblings before reversing so the first occurrence wins locally.
		if len(set.direct) > 1 {
			items := fileSet{direct: set.direct}
			set.direct = items.flatten()
			slices.Reverse(set.direct)
		}
		if len(set.transitive) > 1 {
			seen := make(map[*fileSet]bool, len(set.transitive))
			set.transitive = slices.DeleteFunc(set.transitive, func(child *fileSet) bool {
				dup := seen[child]
				seen[child] = true
				return dup
			})
			slices.Reverse(set.transitive)
		}
	}
	return set, nil
}

func isSingletonDepset(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var set *fileSet
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &set); err != nil {
		return nil, err
	}
	return starlark.Bool(len(set.flatten()) == 1), nil
}

func (s *fileSet) appendNames(names []string) []string {
	for _, item := range s.flatten() {
		names = append(names, item.(*ruleFile).name)
	}
	return names
}

// Starlark providers can contain unhashable lists and nested depset DAGs.
// Index only direct scalar fields, then compare the full provider on a
// collision. Equal structs have the same fields in the same sorted order.
func providerBucket(v *starlarkstruct.Struct) uint32 {
	var hash uint32
	for _, field := range v.Entries() {
		switch field.(type) {
		case labelValue, *ruleFile, starlark.String, starlark.Bool, starlark.Int, starlark.Float:
			h, _ := field.Hash()
			hash = hash*16777619 ^ h
		}
	}
	return hash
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
	var native *starlark.Set
	var providers map[uint32][]starlark.Value
	var visit func(*fileSet)
	visit = func(node *fileSet) {
		if visited[node] {
			return
		}
		visited[node] = true
		// Default-order parents can mix children with different orders.
		if node.order != "preorder" {
			for _, child := range node.transitive {
				visit(child)
			}
		}
		for _, item := range node.direct {
			var name string
			switch v := item.(type) {
			case *ruleFile:
				name = v.name
			case *symlinkEntry:
				name = v.dest + "\x00" + v.file.name
			case starlark.String:
				name = string(v)
			case *ccLinkerInput, constraintInfo, platformValue:
				if native == nil {
					native = starlark.NewSet(0)
				}
				n := native.Len()
				if err := native.Insert(v); err != nil || n != native.Len() {
					s.flat = append(s.flat, item)
				}
				continue
			default:
				if providers == nil {
					providers = make(map[uint32][]starlark.Value)
				}
				var key uint32
				if info, ok := item.(*starlarkstruct.Struct); ok {
					key = providerBucket(info)
				}
				bucket := providers[key]
				if !slices.ContainsFunc(bucket, func(prev starlark.Value) bool {
					equal, _ := starlark.Equal(prev, item)
					return equal
				}) {
					providers[key] = append(bucket, item)
					s.flat = append(s.flat, item)
				}
				continue
			}
			if !seen[name] {
				s.flat = append(s.flat, item)
				seen[name] = true
			}
		}
		if node.order == "preorder" {
			for _, child := range node.transitive {
				visit(child)
			}
		}
	}
	visit(s)
	// Only the root controls the final reversal. A shared dependency now
	// comes after every dependent, even through a diamond.
	if s.order == "topological" {
		slices.Reverse(s.flat)
	}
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

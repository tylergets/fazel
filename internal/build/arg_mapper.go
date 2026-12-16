package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// A tree's members are unknown during analysis. Keep the mapper and the
// helpers it uses as source in the action key, not interpreter bytecode or
// a live loader. On a graph hit even the declaring repository may be absent.
type treeMapper struct {
	Functions []mapperFunction
	Manual    bool
	Trees     []mappedTree
}

type mappedTree struct {
	Short, Package, Owner string
}

type mapperFunction struct {
	File, Name, Source string
	Helpers            map[string]int `json:",omitempty"` // earlier functions by local name
}

var mapperEnv = starlark.StringDict{
	"struct": starlark.NewBuiltin("struct", starlarkstruct.Make),
	"json":   json.Module,
	"proto":  protoModule,
}

func (a *analyzer) treeMapper(fn *starlark.Function, manual bool) (*treeMapper, error) {
	m := &treeMapper{Manual: manual}
	seen := map[*starlark.Function]int{}
	sources := map[string]map[int32]string{}
	var capture func(*starlark.Function) (int, error)
	capture = func(fn *starlark.Function) (int, error) {
		if i, ok := seen[fn]; ok {
			if i < 0 {
				return 0, fmt.Errorf("recursive map_each helper %s", fn.Name())
			}
			return i, nil
		}
		seen[fn] = -1
		globals := fn.Globals()
		file := fn.Position().Filename()
		if sources[file] == nil {
			src, err := a.graph.Repositories.readFile(file)
			if err != nil || cache.Digest(src) != a.graph.Modules[file] {
				return 0, fmt.Errorf("map_each module %s changed during analysis", file)
			}
			defs, err := mapperDefinitions(file, src)
			if err != nil {
				return 0, err
			}
			sources[file] = defs
		}
		f := mapperFunction{File: file, Name: fn.Name(), Source: sources[file][fn.Position().Line]}
		if f.Source == "" {
			return 0, fmt.Errorf("missing definition for tree map_each %s in %s", fn, file)
		}
		// Both load() bindings and closure captures can shadow globals.
		// Follow their actual values, including aliases of imported helpers.
		for i := range fn.NumFreeVars() {
			binding, value := fn.FreeVar(i)
			globals[binding.Name] = value
		}
		// Resolve the definition on its own. The compiler asks for
		// non-local names, excluding arguments and shadowing locals.
		var names []string
		_, err := compileStarlark(file, []byte(f.Source), func(name string) bool {
			if globals.Has(name) {
				names = append(names, name)
				return true
			}
			return mapperEnv.Has(name)
		})
		if err != nil {
			return 0, fmt.Errorf("tree map_each %s: %w", fn, err)
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			switch v := globals[name].(type) {
			case *starlark.Function:
				i, err := capture(v)
				if err != nil {
					return 0, err
				}
				if f.Helpers == nil {
					f.Helpers = map[string]int{}
				}
				f.Helpers[name] = i
			case starlark.Bool, starlark.Int, starlark.String, starlark.NoneType:
				f.Source = name + " = " + v.String() + "\n" + f.Source
			default:
				return 0, fmt.Errorf("tree map_each %s: unsupported global %s (%s)", fn, name, v.Type())
			}
		}
		seen[fn] = len(m.Functions)
		m.Functions = append(m.Functions, f)
		return seen[fn], nil
	}
	_, err := capture(fn)
	return m, err
}

func mapperDefinitions(file string, src []byte) (map[int32]string, error) {
	text := strings.ReplaceAll(strings.ReplaceAll(string(src), "\r\n", "\n"), "\r", "\n")
	mod, err := syntax.Parse(file, text, 0)
	if err != nil {
		return nil, err
	}
	lines := strings.SplitAfter(text, "\n")
	defs := map[int32]string{}
	syntax.Walk(mod, func(stmt syntax.Node) bool {
		if def, ok := stmt.(*syntax.DefStmt); ok {
			start, end := def.Span()
			// Nested callbacks can share a name. Move only the def to
			// column one, preserving indentation inside multiline strings.
			defs[start.Line] = strings.TrimLeft(strings.Join(lines[start.Line-1:end.Line], ""), " \t")
		}
		return true
	})
	return defs, nil
}

// Recompile only on a miss, with no filesystem, load or rule bindings.
func (m *treeMapper) function(thread *starlark.Thread) (*starlark.Function, error) {
	var functions []*starlark.Function
	for _, f := range m.Functions {
		env := maps.Clone(mapperEnv)
		for name, i := range f.Helpers {
			if i < 0 || i >= len(functions) {
				return nil, fmt.Errorf("invalid tree map_each helper %s", name)
			}
			env[name] = functions[i]
		}
		program, err := compileStarlark(f.File, []byte(f.Source), env.Has)
		if err != nil {
			return nil, err
		}
		globals, err := program.Init(thread, env)
		if err != nil {
			return nil, err
		}
		globals.Freeze()
		fn, ok := globals[f.Name].(*starlark.Function)
		if !ok {
			return nil, fmt.Errorf("missing tree map_each function %s", f.Name)
		}
		functions = append(functions, fn)
	}
	if len(functions) == 0 {
		return nil, fmt.Errorf("empty tree map_each")
	}
	return functions[len(functions)-1], nil
}

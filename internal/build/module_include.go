package build

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// Included files share the declaration builtins (and hence the module's
// imports, extensions and registrations), but each has its own globals.
func (r *resolver) execModule(repo, filename string, data []byte, env starlark.StringDict) error {
	thread := &starlark.Thread{Name: filename}
	if !bytes.Contains(data, []byte("include")) {
		_, err := starlark.ExecFile(thread, filename, data, env)
		return err
	}
	var stack []string
	modern := r.separator == "+"
	env[includeDirective] = starlark.NewBuiltin("include", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if repo != "" {
			if len(kwargs) > 0 && kwargs[0][1] == starlark.True {
				return starlark.None, nil
			}
			if !modern || r.overrides[repo] == "" && r.pins[strings.TrimSuffix(repo, r.separator)].archive == nil {
				return nil, fmt.Errorf("include() requires the root module or a Bazel 9 non-registry override")
			}
		}
		text := string(args[0].(starlark.String))
		l, err := parseLabel("", text)
		base := path.Base(l.name)
		if err != nil || !strings.HasPrefix(text, "//") || strings.HasPrefix(base, ".") || !strings.HasSuffix(base, ".MODULE.bazel") {
			return nil, fmt.Errorf("invalid include label %q: expected //pkg:file.MODULE.bazel", text)
		}
		if repo != "" {
			l.pkg = path.Join("external", repo, l.pkg)
		}
		name := path.Join(l.pkg, l.name)
		if repo == "" && strings.HasPrefix(name, "external/") {
			return nil, fmt.Errorf("invalid include label %q", text)
		}
		if slices.Contains(stack, name) {
			return nil, fmt.Errorf("include() cycle: %s -> %s", strings.Join(stack, " -> "), name)
		}
		pkg, err := r.a.lookup(l.pkg)
		if err != nil {
			return nil, err
		}
		if pkg.name == "" {
			return nil, fmt.Errorf("no BUILD file for include %s", text)
		}
		r.a.graph.Packages[l.pkg] = pkg.digest
		src, err := r.a.graph.Repositories.readFile(name)
		if err != nil {
			return nil, fmt.Errorf("include %s: %w", text, err)
		}
		digest := cache.Digest(src)
		r.a.graph.Modules[name] = digest
		if repo == "" {
			r.a.watchRoot(name, digest)
		}
		stack = append(stack, name)
		err = runModuleFile(thread, name, src, env, modern)
		stack = stack[:len(stack)-1]
		return starlark.None, err
	})
	return runModuleFile(thread, filename, data, env, modern)
}

// Only direct, top-level literal calls are directives. Bind those calls
// under a name unavailable to source code so "include" can still be a
// variable (e.g. a module extension proxy), never a first-class builtin.
const includeDirective = "<include>"

func runModuleFile(thread *starlark.Thread, name string, data []byte, env starlark.StringDict, modern bool) error {
	file, err := syntax.Parse(name, data, 0)
	if err != nil {
		return err
	}
	for _, stmt := range file.Stmts {
		if assign, ok := stmt.(*syntax.AssignStmt); ok {
			if id, ok := assign.LHS.(*syntax.Ident); ok && id.Name == "include" {
				break
			}
		}
		expr, ok := stmt.(*syntax.ExprStmt)
		if !ok {
			continue
		}
		call, ok := expr.X.(*syntax.CallExpr)
		if !ok {
			continue
		}
		id, ok := call.Fn.(*syntax.Ident)
		if !ok || id.Name != "include" {
			continue
		}
		if !validIncludeArgs(call.Args, modern) {
			return fmt.Errorf("%s: include() requires a literal label", id.NamePos)
		}
		id.Name = includeDirective
	}
	program, err := starlark.FileProgram(file, env.Has)
	if err != nil {
		return err
	}
	_, err = program.Init(thread, env)
	return err
}

func validIncludeArgs(args []syntax.Expr, modern bool) bool {
	if len(args) == 0 {
		return false
	}
	if lit, ok := args[0].(*syntax.Literal); !ok || lit.Token != syntax.STRING {
		return false
	}
	if len(args) == 1 {
		return true
	}
	kw, ok := args[1].(*syntax.BinaryExpr)
	if !modern || len(args) != 2 || !ok || kw.Op != syntax.EQ {
		return false
	}
	key, _ := kw.X.(*syntax.Ident)
	value, _ := kw.Y.(*syntax.Ident)
	return key != nil && key.Name == "dev_dependency" && value != nil && (value.Name == "True" || value.Name == "False")
}

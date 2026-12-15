package build

import (
	"fmt"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

// Keep the native graph intact when Starlark forwards a context. Only
// construct the depset DAG for a field if a consumer actually reads it.
type compilationContext struct{ info *ccInfo }

func (*compilationContext) Type() string         { return "CompilationContext" }
func (*compilationContext) String() string       { return "<CompilationContext>" }
func (*compilationContext) Freeze()              {}
func (*compilationContext) Truth() starlark.Bool { return true }
func (*compilationContext) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: CompilationContext")
}
func (*compilationContext) AttrNames() []string {
	return []string{"defines", "direct_headers", "direct_private_headers", "direct_public_headers", "direct_textual_headers",
		"external_includes", "framework_includes", "headers", "includes", "local_defines", "quote_includes", "system_includes", "validation_artifacts"}
}

func (c *compilationContext) Attr(name string) (starlark.Value, error) {
	if !slices.Contains(c.AttrNames(), name) {
		return nil, nil
	}
	return c.info.compilationField(name), nil
}

var compilationFlags = map[string]string{
	"includes": "-I", "quote_includes": "-iquote", "system_includes": "-isystem", "framework_includes": "-F",
	"defines": "-D",
}

func (c *ccInfo) compilationField(name string) starlark.Value {
	if c.compileFrom != nil {
		return c.compileFrom.compilationField(name)
	}
	if v := c.compilation[name]; v != nil {
		return v
	}
	if c.compilation == nil {
		c.compilation = make(starlark.StringDict)
	}
	if strings.HasPrefix(name, "direct_") {
		c.directHeaders()
		return c.compilation[name]
	}
	set := &fileSet{}
	switch name {
	case "headers":
		public := len(c.headers) - c.textualCount
		for _, files := range [][]string{c.headers[:public], c.headers[public:]} {
			if !slices.IsSorted(files) {
				files = slices.Clone(files)
				slices.Sort(files)
			}
			set.direct = append(set.direct, c.headerFiles(files, true)...)
		}
		set.direct = append(set.direct, c.headerFiles(c.srcHeaders, false)...)
	case "local_defines":
		set.elementType = "string"
		for _, d := range c.localDefines {
			set.direct = append(set.direct, starlark.String(d))
		}
	case "defines":
		set.elementType = "string"
		for _, flag := range c.exportFlags {
			if d, ok := strings.CutPrefix(flag, "-D"); ok {
				set.direct = append(set.direct, starlark.String(d))
			}
		}
	case "includes", "quote_includes", "system_includes", "framework_includes":
		// Search a library's own directories before its dependencies.
		set.elementType, set.order = "string", "preorder"
		if name == "quote_includes" && c.bin != "" {
			set.direct = starlark.Tuple{starlark.String("."), starlark.String(c.bin)}
		}
		for _, flags := range [][]string{c.flags, c.exportFlags} {
			for _, flag := range flags {
				if dir, ok := strings.CutPrefix(flag, compilationFlags[name]); ok {
					set.direct = append(set.direct, starlark.String(dir))
				}
			}
		}
	}
	if name != "local_defines" {
		for _, dep := range c.deps {
			if child := dep.compilationField(name).(*fileSet); child.Truth() {
				set.transitive = append(set.transitive, child)
			}
		}
	}
	c.compilation[name] = set
	return set
}

func (c *ccInfo) headerFiles(names []string, virtual bool) starlark.Tuple {
	var files starlark.Tuple
	add := func(name string, owner label) {
		rel, _ := relativeFile(name, "")
		files = append(files, &ruleFile{name: name, short: shortPath(rel), owner: owner})
	}
	if virtual && len(names) != 0 && len(c.virtual) != 0 {
		aliases := make(map[string]string, len(c.virtual))
		for alias, original := range c.virtual {
			aliases[original] = alias
		}
		for _, name := range names {
			add(aliases[name], c.owner)
		}
	}
	for _, name := range names {
		owner := c.owner
		if !strings.HasPrefix(name, "bazel-out/") {
			owner.name = strings.TrimPrefix(name, owner.pkg+"/")
		}
		add(name, owner)
	}
	return files
}

func (c *ccInfo) directHeaders() {
	if c.customCompilation {
		c.setDirectHeaders(c.compilation["headers"].(*fileSet).flatten(), nil, nil)
		return
	}
	var public, private, textual starlark.Tuple
	split := len(c.headers) - c.textualCount
	classify := func(files starlark.Tuple, group *starlark.Tuple) {
		for _, f := range files {
			if strings.HasSuffix(f.(*ruleFile).name, ".inc") {
				textual = append(textual, f)
			} else {
				*group = append(*group, f)
			}
		}
	}
	classify(c.headerFiles(c.headers[:split], true), &public)
	classify(c.headerFiles(c.srcHeaders, false), &private)
	textual = append(textual, c.headerFiles(c.headers[split:], true)...)
	c.setDirectHeaders(public, private, textual)
}

func (c *ccInfo) setDirectHeaders(public, private, textual starlark.Tuple) {
	var all starlark.Tuple
	for _, group := range []struct {
		name  string
		items starlark.Tuple
	}{{"direct_public_headers", public}, {"direct_private_headers", private}, {"direct_textual_headers", textual}} {
		for _, dep := range c.deps[:c.directDeps] {
			for f := range dep.compilationField(group.name).(*starlark.List).Elements() {
				group.items = append(group.items, f)
			}
		}
		items := fileSet{direct: group.items}
		files := items.flatten()
		if group.name != "direct_textual_headers" {
			all = append(all, files...)
		}
		list := starlark.NewList(files)
		list.Freeze()
		c.compilation[group.name] = list
	}
	list := starlark.NewList(all)
	list.Freeze()
	c.compilation["direct_headers"] = list
}

func createCompilationContext(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var headers, includes, quote, system, framework, defines, local *fileSet
	var public, private, textual starlark.Iterable
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs,
		"headers??", &headers, "includes??", &includes, "quote_includes??", &quote,
		"system_includes??", &system, "framework_includes??", &framework, "defines??", &defines, "local_defines??", &local,
		"direct_public_headers?", &public, "direct_private_headers?", &private, "direct_textual_headers?", &textual); err != nil {
		return nil, err
	}
	info := &ccInfo{customCompilation: true, compilation: make(starlark.StringDict)}
	if headers != nil {
		if headers.elementType != "" {
			return nil, fmt.Errorf("expected a depset of headers")
		}
		info.compilation["headers"] = headers
	}
	for _, field := range []struct {
		name string
		set  *fileSet
	}{{"includes", includes}, {"quote_includes", quote}, {"system_includes", system}, {"framework_includes", framework}, {"defines", defines}, {"local_defines", local}} {
		if field.set == nil {
			continue
		}
		if field.set.Truth() && field.set.elementType != "string" {
			return nil, fmt.Errorf("%s: expected a depset of strings", field.name)
		}
		info.compilation[field.name] = field.set
	}
	var groups [3]starlark.Tuple
	for i, list := range []starlark.Iterable{public, private, textual} {
		if list != nil {
			for f := range starlark.Elements(list) {
				if _, ok := f.(*ruleFile); !ok {
					return nil, fmt.Errorf("expected header File, got %s", f.Type())
				}
				groups[i] = append(groups[i], f)
			}
		}
	}
	if len(groups[0]) == 0 && headers != nil {
		if len(groups[1])+len(groups[2]) == 0 {
			return &compilationContext{info: info}, nil
		}
		groups[0] = headers.flatten()
	}
	info.setDirectHeaders(groups[0], groups[1], groups[2])
	return &compilationContext{info: info}, nil
}

// A custom context may just pass through another rule. Convert it to GCC
// inputs only when a native consumer compiles a translation unit.
func (c *ccInfo) appendCompilationInputs(headers, flags []string) ([]string, []string) {
	if files, ok := c.compilation["headers"].(*fileSet); ok {
		headers = files.appendNames(headers)
	}
	for _, name := range []string{"includes", "quote_includes", "system_includes", "framework_includes", "defines"} {
		if set, ok := c.compilation[name].(*fileSet); ok {
			prefix := compilationFlags[name]
			for _, value := range set.flatten() {
				flags = append(flags, prefix+string(value.(starlark.String)))
			}
		}
	}
	return headers, flags
}

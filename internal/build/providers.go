package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var instrumentedFilesInfo = &provider{key: "InstrumentedFilesInfo"}

// Fazel builds without coverage instrumentation. Rules still propagate
// InstrumentedFilesInfo, with empty instrumented and metadata file sets.
var coverageCommon = record("coverage_common", starlark.StringDict{
	"instrumented_files_info": starlark.NewBuiltin("instrumented_files_info", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var ctx *ruleContext
		var sources, deps, extensions stringList
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx, "source_attributes?", &sources, "dependency_attributes?", &deps, "extensions??", &extensions); err != nil {
			return nil, err
		}
		return starlarkstruct.FromStringDict(instrumentedFilesInfo, starlark.StringDict{
			"instrumented_files": new(fileSet), "metadata_files": new(fileSet),
		}), nil
	}),
})

// required_providers is either one conjunction or a list of alternatives.
func (t target) satisfies(required *starlark.List) (bool, error) {
	if required.Len() == 0 {
		return true, nil
	}
	if _, nested := required.Index(0).(*starlark.List); !nested {
		return t.hasProviders(required)
	}
	for item := range required.Elements() {
		group, ok := item.(*starlark.List)
		if !ok {
			return false, fmt.Errorf("expected provider list, got %s", item)
		}
		if match, err := t.hasProviders(group); err != nil || match {
			return match, err
		}
	}
	return false, nil
}

func (t target) hasProviders(required *starlark.List) (bool, error) {
	for item := range required.Elements() {
		if item == defaultInfoBuiltin {
			continue
		}
		p, ok := item.(*provider)
		if !ok {
			return false, fmt.Errorf("unsupported required_providers %s", required)
		}
		if t.providers[p.key] == nil {
			if p.key == "ProtoInfo" && t.proto != nil || p.key == "CcInfo" && t.cc != nil || p.key == "JavaInfo" && t.java != nil {
				continue
			}
			return false, nil
		}
	}
	return true, nil
}

type aspect struct {
	key, defPkg        string
	impl               starlark.Callable
	attrs, fragments   stringList
	defaults           []pendingAttr
	toolchains         toolchainRequirements
	required, provides *starlark.List
	tools              starlark.Callable
	unsupported        string
}

func (d *aspect) String() string      { return "<aspect " + d.impl.Name() + ">" }
func (*aspect) Type() string          { return "aspect" }
func (*aspect) Truth() starlark.Bool  { return true }
func (*aspect) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: aspect") }
func (d *aspect) Freeze() {
	d.impl.Freeze()
	for _, attr := range d.defaults {
		f := attr.field
		if f.def != nil {
			f.def.Freeze()
		}
		if f.aspects != nil {
			f.aspects.Freeze()
		}
	}
	if d.tools != nil {
		d.tools.Freeze()
	}
	if d.required != nil {
		d.required.Freeze()
	}
	if d.provides != nil {
		d.provides.Freeze()
	}
}

func (p *loader) defineAspect(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	def := &aspect{defPkg: p.definingPackage(thread)}
	var propagated starlark.Value
	var fields *starlark.Dict
	var requiredAspects, requires *starlark.List
	var doc string
	if err := starlark.UnpackArgs("aspect", args, kwargs, "implementation", &def.impl, "attr_aspects?", &def.attrs, "doc?", &doc,
		"fragments?", &def.fragments, "toolchains_aspects?", &propagated,
		"required_aspect_providers?", &requiredAspects, "requires?", &requires,
		"attrs?", &fields, "required_providers?", &def.required, "provides?", &def.provides, "toolchains?", &def.toolchains); err != nil {
		return nil, err
	}
	if fields != nil {
		schema, err := p.ruleFields(def.impl, fields)
		if err != nil {
			return nil, err
		}
		def.defaults = make([]pendingAttr, len(schema))
		for i := range schema {
			f := &schema[i]
			def.defaults[i].field = f
			if !strings.HasPrefix(f.name, "_") || f.kind == "output" || f.kind == "output_list" {
				def.unsupported = "parameter " + f.name
			} else if f.unsupported != "" {
				def.unsupported = f.name + ": " + f.unsupported
			}
		}
	}
	def.tools, _ = propagated.(starlark.Callable)
	// Unsupported options only matter on targets satisfying required_providers.
	switch {
	case def.tools == nil && propagated != nil && bool(propagated.Truth()):
		def.unsupported = "toolchains_aspects"
	case requiredAspects != nil && requiredAspects.Len() != 0:
		def.unsupported = "required_aspect_providers"
	case requires != nil && requires.Len() != 0:
		def.unsupported = "requires"
	case slices.ContainsFunc(def.fragments, func(s string) bool { return s != "cpp" && s != "platform" }):
		def.unsupported = "fragments"
	}
	return def, nil
}

func (a *analyzer) dependency(dep label, child target) *dependency {
	d := &dependency{labelValue: labelValue{dep}, cfg: child.cfg, files: child.defaults, providers: child.providers}
	// A Starlark dependency may forward only CcInfo. Leave the library's
	// default archives and shared objects deferred until a file is used.
	if child.cc != nil && d.providers[ccInfoProvider.key] == nil {
		d.providers = starlark.StringDict{ccInfoProvider.key: nativeCcInfo(child.cc)}
		maps.Copy(d.providers, child.providers)
	}
	if d.files == nil {
		d.files = &fileSet{}
		for _, file := range child.files {
			if tree := a.treeFiles[file]; tree != nil {
				d.files.direct = append(d.files.direct, tree)
				continue
			}
			rel, _ := relativeFile(file, a.binPrefix())
			f := &ruleFile{name: file, short: shortPath(rel), owner: dep}
			if producer := a.producers[file]; producer != nil {
				f.symlink = producer.LinkTarget != ""
			}
			d.files.direct = append(d.files.direct, f)
		}
		// Singleton filegroups expose their file without making it a
		// top-level program or adding it to default_runfiles.
		if len(d.files.direct) == 1 {
			switch child.class {
			case "source file", "generated file", "filegroup":
				d.fileTool = d.files.direct[0].(*ruleFile)
			}
		}
	}
	if len(child.programs) == 1 || len(child.runfiles)+len(child.roots) != 0 || child.defaultSet != nil || child.dataSet != nil {
		d.runtime = &dependencyRuntime{bin: a.binPrefix(), native: child.runfiles, roots: child.roots, defaults: child.defaultSet, data: child.dataSet}
		if len(child.programs) == 1 {
			d.runtime.program = child.programs[0]
		}
	}
	return d
}

func (s stringList) list() *starlark.List {
	items := make([]starlark.Value, len(s))
	for i, text := range s {
		items[i] = starlark.String(text)
	}
	return starlark.NewList(items)
}

func (a *analyzer) aspectRule(l label, r *rule, def *aspect, kind string) (*starlarkstruct.Struct, error) {
	attrs := starlark.StringDict{"name": starlark.String(l.name), "tags": r.tags.list()}
	files := fileAttributes{}
	if r.executable || len(r.args) > 0 {
		attrs["args"] = r.args.list()
	}
	if r.custom != nil {
		maps.Copy(attrs, r.custom.values)
		files = r.custom.files
	} else {
		inputs := map[string]stringList{"srcs": r.srcs, "data": r.data, "toolchains": r.templateDeps}
		switch {
		case r.cc != nil:
			inputs["deps"], inputs["hdrs"], inputs["textual_hdrs"] = r.cc.deps, r.cc.hdrs, r.cc.textual
		case r.java != nil:
			inputs["deps"], inputs["runtime_deps"], inputs["exports"] = r.java.deps, r.java.runtime, r.java.exports
			if r.kind == "java_import" {
				delete(inputs, "srcs")
				inputs["jars"] = r.srcs
			}
		case r.proto != nil:
			inputs["deps"], inputs["exports"] = r.proto.deps, r.proto.exports
		case strings.HasPrefix(r.kind, "py_") || strings.HasPrefix(r.kind, "sh_"):
			inputs["deps"] = r.runtimeDeps
		}
		for _, key := range slices.Sorted(maps.Keys(inputs)) {
			labels := inputs[key]
			deps := make([]starlark.Value, 0, len(labels))
			files[key] = nil
			for _, text := range labels {
				dep, err := a.parseLabel(l.pkg, text)
				if err != nil {
					return nil, err
				}
				t, err := a.resolve(dep, l.pkg)
				if err != nil {
					return nil, err
				}
				d := a.dependency(dep, t)
				deps = append(deps, d)
				files[key] = append(files[key], d.files)
			}
			attrs[key] = starlark.NewList(deps)
		}
	}
	keys := def.attrs
	if slices.Contains(keys, "*") {
		keys = files.AttrNames()
	}
	for _, name := range keys {
		if _, ok := files[name]; !ok {
			continue
		}
		v, err := def.propagate(attrs[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", l, name, err)
		}
		attrs[name] = v
	}
	tools, err := a.aspectToolchains(l, r, def)
	if err != nil {
		return nil, err
	}
	attrs.Freeze()
	return record("rule", starlark.StringDict{
		"kind": starlark.String(kind), "attr": record("attr", attrs), "files": &files, "toolchains": tools,
	}), nil
}

// A propagation callback sees attribute values before Labels become
// configured Targets. Only visit types the genrule actually requested.
func (a *analyzer) aspectToolchains(l label, r *rule, def *aspect) (*starlark.Dict, error) {
	fn := def.tools
	if fn == nil {
		return emptyDict, nil
	}
	labels := make([]starlark.Value, 0, len(r.templateDeps))
	for _, text := range r.templateDeps {
		dep, err := a.parseLabel(l.pkg, text)
		if err != nil {
			return nil, err
		}
		labels = append(labels, labelValue{dep})
	}
	attr := record("attr", starlark.StringDict{
		"tags":       record("attribute", starlark.StringDict{"value": r.tags.list()}),
		"toolchains": record("attribute", starlark.StringDict{"value": starlark.NewList(labels)}),
	})
	ctx := record("propagation_ctx", starlark.StringDict{
		"rule": record("rule", starlark.StringDict{"attr": attr, "kind": starlark.String(r.kind)}),
	})
	ctx.Freeze()
	requested, err := starlark.Call(a.thread(l.String()), fn, starlark.Tuple{ctx}, nil)
	if err != nil {
		return nil, err
	}
	types, ok := requested.(*starlark.List)
	if !ok {
		return nil, fmt.Errorf("toolchains_aspects must return a list, got %s", requested.Type())
	}
	if types.Len() == 0 {
		return emptyDict, nil
	}
	result := starlark.NewDict(types.Len())
	for value := range types.Elements() {
		typ, ok := value.(labelValue)
		if !ok || r.kind != "genrule" || !slices.Contains(labels, value) {
			return nil, fmt.Errorf("%s: unsupported aspect toolchain %s", l, value)
		}
		selected, err := a.requiredToolchain(typ.label)
		if err != nil {
			return nil, err
		}
		if selected.impl.name == "" {
			return nil, fmt.Errorf("cannot apply an aspect to built-in toolchain %s", typ)
		}
		edge := a.dependency(selected.impl, selected.target)
		if err := edge.applyAspects(starlark.Tuple{def}); err != nil {
			return nil, fmt.Errorf("%s: %w", selected.impl, err)
		}
		// ctx.rule.toolchains exposes the aspect's providers, not private
		// providers of the toolchain implementation.
		extra := starlark.NewDict(0)
		for k, v := range edge.providers {
			if selected.target.providers[k] == nil {
				if err := extra.SetKey(v.(providerInstance).Constructor(), v); err != nil {
					return nil, err
				}
			}
		}
		if err := result.SetKey(typ, extra); err != nil {
			return nil, err
		}
	}
	result.Freeze()
	return result, nil
}

// Rebuild only the selected attributes. The configured dependencies are
// shared with the original rule and may be visited by unrelated aspects.
func (def *aspect) propagate(value starlark.Value) (starlark.Value, error) {
	switch v := value.(type) {
	case *dependency:
		if v.cfg == nil {
			return v, nil
		}
		edge := *v
		if err := edge.applyAspects(starlark.Tuple{def}); err != nil {
			return nil, fmt.Errorf("%s: %w", v.label, err)
		}
		return &edge, nil
	case *starlark.List:
		items := make([]starlark.Value, v.Len())
		for i := range items {
			item, err := def.propagate(v.Index(i))
			if err != nil {
				return nil, err
			}
			items[i] = item
		}
		return starlark.NewList(items), nil
	case *starlark.Dict:
		dict := starlark.NewDict(v.Len())
		for _, pair := range v.Items() {
			for i, item := range pair {
				dep, err := def.propagate(item)
				if err != nil {
					return nil, err
				}
				pair[i] = dep
			}
			if err := dict.SetKey(pair[0], pair[1]); err != nil {
				return nil, err
			}
		}
		return dict, nil
	}
	return value, nil
}

// Each aspect sees the original target. Never merge other providers into
// a cached aspect result or into the rule's own provider dictionary.
func (d *dependency) applyAspects(aspects starlark.Iterable) error {
	a := d.cfg
	if a == nil { // source and generated files
		return nil
	}
	l, err := a.followAliases(d.label)
	if err != nil {
		return err
	}
	child, ok := a.done[l]
	if !ok {
		return fmt.Errorf("missing configured aspect target %s", l)
	}
	var merged starlark.StringDict
	for item := range starlark.Elements(aspects) {
		def, ok := item.(*aspect)
		if !ok {
			return fmt.Errorf("invalid aspect %s", item)
		}
		if def.required != nil {
			match, err := child.satisfies(def.required)
			if err != nil {
				return err
			}
			if !match {
				continue
			}
		}
		extra, err := a.aspectProviders(l, child, def)
		if err != nil {
			return err
		}
		for key, info := range extra {
			if merged == nil {
				merged = make(starlark.StringDict, len(d.providers)+len(extra))
				maps.Copy(merged, d.providers)
			}
			if merged[key] != nil {
				return fmt.Errorf("duplicate provider %s", key)
			}
			merged[key] = info
		}
	}
	if merged != nil {
		d.providers = merged
	}
	return nil
}

type aspectKey struct {
	label
	name  string
	local *aspect
}

// A diamond visits its shared subtree once per configuration, even when
// different packages loaded the same exported aspect independently.
func (a *analyzer) aspectProviders(l label, child target, def *aspect) (starlark.StringDict, error) {
	key := aspectKey{label: l, name: def.key}
	if key.name == "" {
		key.local = def
	}
	if cached, ok := a.aspects[key]; ok {
		if cached == nil {
			return nil, fmt.Errorf("aspect cycle at %s", l)
		}
		return cached, nil
	}
	if def.unsupported != "" {
		return nil, fmt.Errorf("unsupported aspect %s on %s", def.unsupported, def.impl.Name())
	}
	if a.aspects == nil {
		a.aspects = make(map[aspectKey]starlark.StringDict)
	}
	a.aspects[key] = nil
	r := a.files[l.pkg].rules[l.name]
	underlying, err := a.aspectRule(l, r, def, child.class)
	if err != nil {
		return nil, err
	}
	actions := ruleActions{analyzer: a, owner: l}
	ctx := &ruleContext{
		rule: underlying, actions: &actions,
		cpp: slices.Contains(def.fragments, "cpp"), platform: slices.Contains(def.fragments, "platform"),
	}
	// ctx.rule holds the visited target; ctx.attr and ctx.toolchains belong
	// to the aspect and resolve relative to the aspect's defining package.
	if len(def.defaults) == 0 && len(def.toolchains) == 0 {
		ctx.attr, ctx.file = record("attr", nil), record("file", nil)
		ctx.executable, ctx.toolchains = record("executable", nil), emptyDict
	} else {
		params := &rule{name: l.name, custom: &customRule{
			defPkg: def.defPkg, toolchains: def.toolchains, deferred: def.defaults,
			values: starlark.StringDict{}, inputs: map[string]inputAttr{},
		}}
		if _, err := a.configureContext(l, params, ctx); err != nil {
			return nil, err
		}
	}
	result, err := starlark.Call(a.thread(l.String()), def.impl, starlark.Tuple{a.dependency(l, child), ctx}, nil)
	if err != nil {
		return nil, err
	}
	if err := actions.finish(); err != nil {
		return nil, err
	}
	extra := target{providers: starlark.StringDict{}}
	if err := extra.acceptProviders(result, true); err != nil {
		return nil, err
	}
	if def.provides != nil {
		for item := range def.provides.Elements() {
			if p, ok := item.(*provider); !ok || extra.providers[p.key] == nil {
				return nil, fmt.Errorf("aspect did not return advertised provider %s", item)
			}
		}
	}
	a.aspects[key] = extra.providers
	return extra.providers, nil
}

// Each BUILD evaluation binds its own native functions. Identify providers
// across those evaluations by their defining module and exported name.
type provider struct {
	key    string
	fields map[string]bool
	init   starlark.Callable
}

func (p *provider) String() string     { return p.key }
func (p *provider) Name() string       { return p.key }
func (*provider) Type() string         { return "Provider" }
func (*provider) Freeze()              {}
func (*provider) Truth() starlark.Bool { return true }
func (p *provider) Hash() (uint32, error) {
	if p.key == "" {
		return 0, fmt.Errorf("cannot hash an unexported provider")
	}
	return starlark.String(p.key).Hash()
}

func (p *provider) CallInternal(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if p.init != nil {
		v, err := starlark.Call(thread, p.init, args, kwargs)
		if err != nil {
			return nil, err
		}
		dict, ok := v.(*starlark.Dict)
		if !ok {
			return nil, fmt.Errorf("%s: provider initializer must return a dictionary", p)
		}
		args, kwargs = nil, dict.Items()
	}
	return p.construct(args, kwargs)
}

func (p *provider) construct(args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if p == ccInfoProvider {
		return newCcInfo(args, kwargs)
	}
	if p.key == "FeatureFlagInfo" {
		var value string
		if err := starlark.UnpackArgs(p.Name(), args, kwargs, "value", &value); err != nil {
			return nil, err
		}
		return starlarkstruct.FromStringDict(p, starlark.StringDict{"value": starlark.String(value)}), nil
	}
	if p == templateVariableInfo {
		var vars *starlark.Dict
		if err := starlark.UnpackArgs(p.Name(), args, kwargs, "vars", &vars); err != nil {
			return nil, err
		}
		for _, pair := range vars.Items() {
			if pair[0].Type() != "string" || pair[1].Type() != "string" {
				return nil, fmt.Errorf("TemplateVariableInfo requires a string-to-string dictionary")
			}
		}
		return starlarkstruct.FromStringDict(p, starlark.StringDict{"variables": vars}), nil
	}
	if len(args) != 0 {
		return nil, fmt.Errorf("provider requires named fields")
	}
	if p.key == "OutputGroupInfo" {
		groups := make(starlark.StringDict, len(kwargs))
		for _, pair := range kwargs {
			name, _ := starlark.AsString(pair[0])
			value := pair[1]
			switch value.(type) {
			case *starlark.List, starlark.Tuple:
				set, err := newFileSet(nil, nil, starlark.Tuple{value}, nil)
				if err != nil {
					return nil, err
				}
				value = set
			}
			group, ok := value.(*fileSet)
			if !ok || group.elementType != "" {
				return nil, fmt.Errorf("expected files for output group %s", name)
			}
			groups[name] = group
		}
		return &outputGroups{p, groups}, nil
	}
	for _, pair := range kwargs {
		name, ok := starlark.AsString(pair[0])
		if !ok || p.fields != nil && !p.fields[name] {
			return nil, fmt.Errorf("%s: unknown field %s", p, pair[0])
		}
	}
	return starlarkstruct.FromKeywords(p, kwargs), nil
}

type providerInstance interface {
	starlark.HasAttrs
	Constructor() starlark.Value
}

// Unlike ordinary structs, OutputGroupInfo supports dynamic group names.
// Keep the depsets lazy even when a rule enumerates all available groups.
type outputGroups struct {
	ctor   *provider
	groups starlark.StringDict
}

func (g *outputGroups) Constructor() starlark.Value { return g.ctor }
func (*outputGroups) Type() string                  { return "OutputGroupInfo" }
func (g *outputGroups) String() string              { return record("struct", g.groups).String() }
func (g *outputGroups) Freeze()                     { g.groups.Freeze() }
func (*outputGroups) Truth() starlark.Bool          { return true }
func (*outputGroups) Hash() (uint32, error)         { return 0, fmt.Errorf("unhashable: OutputGroupInfo") }
func (g *outputGroups) Len() int                    { return len(g.groups) }
func (g *outputGroups) AttrNames() []string         { return g.groups.Keys() }
func (g *outputGroups) Attr(name string) (starlark.Value, error) {
	return g.groups[name], nil
}
func (g *outputGroups) Has(key starlark.Value) (bool, error) {
	name, ok := starlark.AsString(key)
	return ok && g.groups[name] != nil, nil
}
func (g *outputGroups) Iterate() starlark.Iterator {
	names := make(starlark.Tuple, len(g.groups))
	for i, name := range g.AttrNames() {
		names[i] = starlark.String(name)
	}
	return names.Iterate()
}
func (g *outputGroups) Get(key starlark.Value) (starlark.Value, bool, error) {
	name, ok := starlark.AsString(key)
	if !ok {
		return nil, false, fmt.Errorf("output group names must be strings, got %s instead", key.Type())
	}
	if group := g.groups[name]; group != nil {
		return group, true, nil
	}
	return nil, false, fmt.Errorf("output group %s not present", name)
}

func defineProvider(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var doc string
	var fields starlark.Iterable
	p := new(provider)
	if err := starlark.UnpackArgs("provider", args, kwargs, "doc?", &doc, "fields??", &fields, "init??", &p.init); err != nil {
		return nil, err
	}
	if fields != nil {
		p.fields = make(map[string]bool)
		for v := range starlark.Elements(fields) {
			name, ok := starlark.AsString(v)
			if !ok || p.fields[name] {
				return nil, fmt.Errorf("invalid or duplicate provider field %s", v)
			}
			p.fields[name] = true
		}
	}
	if p.init != nil {
		raw := starlark.NewBuiltin("raw_constructor", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			return p.construct(args, kwargs)
		})
		return starlark.Tuple{p, raw}, nil
	}
	return p, nil
}

// Label-valued ctx.attr entries are configured targets, not label strings.
type dependency struct {
	labelValue
	cfg       *analyzer
	files     *fileSet
	fileTool  *ruleFile
	providers starlark.StringDict
	runtime   *dependencyRuntime
}

type dependencyRuntime struct {
	bin, program   string
	native         []string
	defaults, data *ruleRunfiles
	roots          rootLinks
}

func (r *dependencyRuntime) file(name string) *ruleFile {
	rel, _ := relativeFile(name, r.bin)
	return &ruleFile{name: name, short: shortPath(rel)}
}

func (d *dependency) defaultRunfiles() *ruleRunfiles {
	files := new(fileSet)
	result := runfilesValue(files)
	if r := d.runtime; r != nil {
		if r.defaults != nil {
			// Keep merged library runfiles as a DAG until an executable or
			// native consumer needs the paths.
			files.transitive = []*fileSet{r.defaults.files}
			result.roots = r.defaults.roots
		} else {
			result.roots = r.roots
			files.transitive = []*fileSet{d.files}
			for _, name := range r.native {
				files.direct = append(files.direct, r.file(name))
			}
		}
		if r.program != "" {
			files.direct = append(files.direct, r.file(r.program))
		}
	}
	return result
}

// Unlike a bare File, the provider carries its runfiles even when passed
// through another rule rather than obtained from ctx.executable.
type filesToRun struct {
	*starlarkstruct.Struct
	runtime *dependencyRuntime
}

func (d *dependency) defaultInfo() *starlarkstruct.Struct {
	files := d.defaultRunfiles()
	data := files
	var executable starlark.Value = starlark.None
	if d.fileTool != nil {
		executable = d.fileTool
	}
	if r := d.runtime; r != nil {
		if r.program != "" {
			executable = r.file(r.program)
		}
		if r.data != nil {
			data = r.data
		}
	}
	tool := starlark.StringDict{"executable": executable}
	if d.runtime == nil || d.runtime.program == "" {
		tool["runfiles_manifest"] = starlark.None
	}
	return record("DefaultInfo", starlark.StringDict{
		"files": d.files, "default_runfiles": files, "data_runfiles": data,
		"files_to_run": &filesToRun{record("FilesToRunProvider", tool), d.runtime},
	})
}

func (*dependency) Type() string { return "Target" }
func (*dependency) AttrNames() []string {
	return []string{"data_runfiles", "default_runfiles", "files", "files_to_run", "label"}
}
func (d *dependency) Attr(name string) (starlark.Value, error) {
	switch name {
	case "files":
		return d.files, nil
	case "label":
		return d.labelValue, nil
	case "default_runfiles":
		return d.defaultRunfiles(), nil
	case "data_runfiles", "files_to_run":
		return d.defaultInfo().Attr(name)
	}
	return nil, nil
}

func (d *dependency) Get(key starlark.Value) (starlark.Value, bool, error) {
	if key == defaultInfoBuiltin {
		return d.defaultInfo(), true, nil
	}
	p, ok := key.(*provider)
	if !ok {
		return nil, false, fmt.Errorf("expected a provider, got %s", key.Type())
	}
	info, found := d.providers[p.key]
	return info, found, nil
}

func (t *target) acceptProviders(result starlark.Value, aspect bool) error {
	if result == starlark.None {
		return nil
	}
	var items starlark.Iterable = starlark.Tuple{result}
	if list, ok := result.(*starlark.List); ok {
		items = list
	}
	hasDefault := false
	for item := range starlark.Elements(items) {
		info, ok := item.(providerInstance)
		if !ok {
			return fmt.Errorf("expected provider instance, got %s", item.Type())
		}
		info.Freeze()
		switch ctor := info.Constructor(); ctor {
		case starlark.String("DefaultInfo"):
			if aspect {
				return fmt.Errorf("aspects cannot return DefaultInfo")
			}
			if hasDefault {
				return fmt.Errorf("duplicate DefaultInfo")
			}
			hasDefault = true
			files, _ := info.Attr("files")
			t.defaults, _ = files.(*fileSet)
			if exe, _ := info.Attr("executable"); exe != nil {
				t.programs = []string{exe.(*ruleFile).name}
			}
			if rf, _ := info.Attr("runfiles"); rf != nil {
				t.defaultSet = rf.(*ruleRunfiles)
			}
			if rf, _ := info.Attr("data_runfiles"); rf != nil {
				t.dataSet = rf.(*ruleRunfiles)
			} else if len(t.programs) == 0 {
				t.dataSet = t.defaultSet
			}
		default:
			p, ok := ctor.(*provider)
			if !ok || p.key == "" {
				return fmt.Errorf("expected an exported provider, got %s", ctor)
			}
			if t.providers == nil {
				t.providers = make(starlark.StringDict)
			}
			if t.providers[p.key] != nil {
				return fmt.Errorf("duplicate provider %s", p)
			}
			t.providers[p.key] = info
			if cc, ok := info.(*ccProviderValue); ok {
				t.cc = cc.info
			}
		}
	}
	return nil
}

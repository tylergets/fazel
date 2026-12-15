package build

import (
	"fmt"
	"maps"
	"slices"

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

func defineAspect(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var impl starlark.Callable
	var attrs, fragments stringList
	var propagated starlark.Value
	var fields *starlark.Dict
	var required, requiredAspects, requires, provides *starlark.List
	var toolchains toolchainRequirements
	var doc string
	if err := starlark.UnpackArgs("aspect", args, kwargs, "implementation", &impl, "attr_aspects?", &attrs, "doc?", &doc,
		"fragments?", &fragments, "toolchains_aspects?", &propagated,
		"required_aspect_providers?", &requiredAspects, "requires?", &requires,
		"attrs?", &fields, "required_providers?", &required, "provides?", &provides, "toolchains?", &toolchains); err != nil {
		return nil, err
	}
	// Keep unsupported aspects lazy: rules_js declares propagating aspects
	// that aren't needed on dependencies lacking their required providers.
	def := starlark.StringDict{}
	if required != nil {
		def["required_providers"] = required
	}
	_, dynamic := propagated.(starlark.Callable)
	// Declaring the cpp fragment does not read it. Access still fails
	// when an implementation actually needs C++ feature configuration.
	if len(attrs)+len(toolchains) == 0 && (propagated == nil || dynamic) &&
		(len(fragments) == 0 || len(fragments) == 1 && fragments[0] == "cpp") &&
		fields == nil && requiredAspects == nil && requires == nil {
		def["implementation"] = impl
		if dynamic {
			def["toolchains_aspects"] = propagated
		}
		if provides != nil {
			def["provides"] = provides
		}
	}
	return record("aspect", def), nil
}

func (a *analyzer) dependency(dep label, child target) *dependency {
	d := &dependency{labelValue: labelValue{dep}, files: child.defaults, providers: child.providers}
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

func (a *analyzer) aspectAttributes(l label, r *rule) (starlark.Value, error) {
	attrs := starlark.StringDict{"name": starlark.String(l.name), "tags": r.tags.list()}
	if r.executable || len(r.args) > 0 {
		attrs["args"] = r.args.list()
	}
	if r.custom != nil {
		maps.Copy(attrs, r.custom.values)
	} else {
		for key, labels := range map[string]stringList{"srcs": r.srcs, "data": r.data, "toolchains": r.templateDeps} {
			if labels == nil {
				continue
			}
			deps := make([]starlark.Value, 0, len(labels))
			for _, text := range labels {
				dep, err := a.parseLabel(l.pkg, text)
				if err != nil {
					return nil, err
				}
				t, err := a.resolve(dep, l.pkg)
				if err != nil {
					return nil, err
				}
				deps = append(deps, a.dependency(dep, t))
			}
			attrs[key] = starlark.NewList(deps)
		}
	}
	attrs.Freeze()
	return record("attr", attrs), nil
}

// A propagation callback sees attribute values before Labels become
// configured Targets. Only visit types the genrule actually requested.
func (a *analyzer) aspectToolchains(l label, r *rule, def *starlarkstruct.Struct) (*starlark.Dict, error) {
	fn, _ := def.Attr("toolchains_aspects")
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
		if err := a.applyAspects(edge, selected.target, starlark.NewList([]starlark.Value{def})); err != nil {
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

// Provider-only aspects decorate this edge, not the cached target
// or other attributes that depend on it. Each sees the original providers.
func (a *analyzer) applyAspects(d *dependency, child target, aspects *starlark.List) error {
	switch child.class {
	case "source file", "generated file":
		return nil
	}
	var merged starlark.StringDict
	for aspect := range aspects.Elements() {
		def, ok := aspect.(*starlarkstruct.Struct)
		if !ok || def.Constructor() != starlark.String("aspect") {
			return fmt.Errorf("invalid aspect %s", aspect)
		}
		if required, _ := def.Attr("required_providers"); required != nil {
			match, err := child.satisfies(required.(*starlark.List))
			if err != nil {
				return err
			}
			if !match {
				continue
			}
		}
		fn, _ := def.Attr("implementation")
		if fn == nil {
			return fmt.Errorf("unsupported aspect configuration")
		}
		l, err := a.followAliases(d.label)
		if err != nil {
			return err
		}
		f, err := a.load(l.pkg)
		if err != nil {
			return err
		}
		r := f.rules[l.name]
		if r == nil {
			return fmt.Errorf("missing aspect target %s", l)
		}
		attrs, err := a.aspectAttributes(l, r)
		if err != nil {
			return err
		}
		tools, err := a.aspectToolchains(l, r, def)
		if err != nil {
			return err
		}
		actions := ruleActions{analyzer: a, owner: l}
		ctx := record("aspect_ctx", starlark.StringDict{
			"label":                 labelValue{l},
			"rule":                  record("rule", starlark.StringDict{"kind": starlark.String(child.class), "attr": attrs, "toolchains": tools}),
			"expand_location":       starlark.NewBuiltin("expand_location", actions.expandLocation),
			"expand_make_variables": starlark.NewBuiltin("expand_make_variables", actions.expandMakeVariables),
		})
		base := *d
		base.label = l
		result, err := starlark.Call(a.thread(l.String()), fn, starlark.Tuple{&base, ctx}, nil)
		if err != nil {
			return err
		}
		var extra target
		if err := extra.acceptProviders(result, true); err != nil {
			return err
		}
		if value, _ := def.Attr("provides"); value != nil {
			for item := range value.(*starlark.List).Elements() {
				if p, ok := item.(*provider); !ok || extra.providers[p.key] == nil {
					return fmt.Errorf("aspect did not return advertised provider %s", item)
				}
			}
		}
		for key := range extra.providers {
			if d.providers[key] != nil || merged[key] != nil {
				return fmt.Errorf("duplicate provider %s", key)
			}
		}
		if merged == nil {
			merged = extra.providers
		} else {
			maps.Copy(merged, extra.providers)
		}
	}
	if merged != nil {
		maps.Copy(merged, d.providers)
		d.providers = merged
	}
	return nil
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

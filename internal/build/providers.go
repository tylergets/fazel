package build

import (
	"fmt"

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

// A dependency that lacks a required provider doesn't need the aspect.
// Reject actual applications and unsupported provider predicates.
func appliesTo(aspect starlark.Value, t target) bool {
	def, ok := aspect.(*starlarkstruct.Struct)
	if !ok || def.Constructor() != starlark.String("aspect") {
		return true
	}
	v, _ := def.Attr("required_providers")
	if required, ok := v.(*starlark.List); ok {
		for item := range required.Elements() {
			if p, ok := item.(*provider); ok && t.providers[p.key] == nil {
				if p.key == "ProtoInfo" && t.proto != nil || p.key == "CcInfo" && t.cc != nil || p.key == "JavaInfo" && t.java != nil {
					continue
				}
				return false
			}
		}
	}
	return true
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
	return starlarkstruct.FromKeywords(starlark.String("aspect"), kwargs), nil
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
			if !ok || group.provider != "" {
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

func (d *dependency) defaultInfo() starlark.Value {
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

func (*dependency) Type() string        { return "Target" }
func (*dependency) AttrNames() []string { return []string{"files", "label"} }
func (d *dependency) Attr(name string) (starlark.Value, error) {
	switch name {
	case "files":
		return d.files, nil
	case "label":
		return d.labelValue, nil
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

func (t *target) acceptProviders(result starlark.Value) error {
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
		}
	}
	return nil
}

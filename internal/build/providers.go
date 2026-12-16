package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

var instrumentedFilesInfo = &provider{key: "InstrumentedFilesInfo"}
var runEnvironmentInfo = &provider{key: "RunEnvironmentInfo"}

// Keep declared values and inherited names, never the invoking shell's
// values, in the reusable graph. An inherited value overrides a declaration.
type runEnvironment struct {
	*starlarkstruct.Struct
	entries []string
}

func newRunEnvironment(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	name, param := runEnvironmentInfo.Name(), "environment?"
	if fn != nil {
		name, param = fn.Name(), "environment"
	}
	env := emptyDict
	var inherited starlark.Value = starlark.Tuple{}
	if err := starlark.UnpackArgs(name, args, kwargs, param, &env, "inherited_environment?", &inherited); err != nil {
		return nil, err
	}
	entries, err := environmentEntries(env)
	if err != nil {
		return nil, err
	}
	switch inherited.(type) {
	case *starlark.List, starlark.Tuple:
	default:
		return nil, fmt.Errorf("%s: expected a sequence of environment names", name)
	}
	var names stringList
	for key := range starlark.Elements(inherited.(starlark.Iterable)) {
		k, ok := starlark.AsString(key)
		if !ok || k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("invalid inherited environment name %s", key)
		}
		names = append(names, k)
	}
	info := starlarkstruct.FromStringDict(runEnvironmentInfo, starlark.StringDict{
		"environment": env.Union(emptyDict), "inherited_environment": names.list(),
	})
	info.Freeze()
	return &runEnvironment{info, append(entries, names...)}, nil
}

// Fazel builds without coverage instrumentation. Rules still propagate
// InstrumentedFilesInfo, with empty instrumented and metadata file sets.
var coverageCommon = record("coverage_common", starlark.StringDict{
	"instrumented_files_info": starlark.NewBuiltin("instrumented_files_info", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var ctx *ruleContext
		var sources, deps stringList
		var extensions, metadata starlark.Iterable
		var support, mappings *fileSet
		var env *starlark.Dict
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx, "source_attributes?", &sources,
			"dependency_attributes?", &deps, "extensions??", &extensions, "metadata_files?", &metadata,
			"coverage_support_files?", &support, "coverage_environment?", &env, "reported_to_actual_sources??", &mappings); err != nil {
			return nil, err
		}
		return starlarkstruct.FromStringDict(instrumentedFilesInfo, starlark.StringDict{
			"instrumented_files": new(fileSet), "metadata_files": new(fileSet),
		}), nil
	}),
})

// required_providers is either one conjunction or a list of alternatives.
func (t target) satisfies(required, advertised *starlark.List) (bool, error) {
	if required.Len() == 0 {
		return true, nil
	}
	if _, nested := required.Index(0).(*starlark.List); !nested {
		return t.hasProviders(required, advertised)
	}
	for item := range required.Elements() {
		group, ok := item.(*starlark.List)
		if !ok {
			return false, fmt.Errorf("expected provider list, got %s", item)
		}
		if match, err := t.hasProviders(group, advertised); err != nil || match {
			return match, err
		}
	}
	return false, nil
}

func (t target) hasProviders(required, advertised *starlark.List) (bool, error) {
	for item := range required.Elements() {
		if item == defaultInfoBuiltin {
			continue
		}
		p, ok := item.(*provider)
		if !ok {
			return false, fmt.Errorf("unsupported required_providers %s", required)
		}
		if advertised != nil {
			found := false
			for provided := range advertised.Elements() {
				if v, ok := provided.(*provider); ok && v.key == p.key {
					found = true
					break
				}
			}
			if !found {
				return false, nil
			}
		} else if t.providers[p.key] == nil {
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
	attrs              stringList
	propagation        starlark.Callable
	generatingRules    bool
	fragments          ruleFragments
	defaults           []pendingAttr
	toolchains         toolchainRequirements
	groups             execGroups
	required, provides *starlark.List
	requires           []*aspect
	subrules           subruleList
	aspectProviders    *starlark.List
	tools              starlark.Callable
	unsupported        string
}

func (d *aspect) String() string      { return "<aspect " + d.impl.Name() + ">" }
func (*aspect) Type() string          { return "aspect" }
func (*aspect) Truth() starlark.Bool  { return true }
func (*aspect) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: aspect") }
func (d *aspect) Freeze() {
	d.impl.Freeze()
	if d.propagation != nil {
		d.propagation.Freeze()
	}
	for _, attr := range d.defaults {
		f := attr.field
		if f.def != nil {
			f.def.Freeze()
		}
		for _, def := range f.aspects {
			def.Freeze()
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
	if d.aspectProviders != nil {
		d.aspectProviders.Freeze()
	}
}

func (p *loader) defineAspect(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	def := &aspect{defPkg: p.definingPackage(thread)}
	var fragments stringList
	var attrs, propagated starlark.Value
	var fields *starlark.Dict
	var requires *starlark.List
	var doc string
	if err := starlark.UnpackArgs("aspect", args, kwargs, "implementation", &def.impl, "attr_aspects?", &attrs, "doc?", &doc,
		"apply_to_generating_rules?", &def.generatingRules,
		"fragments?", &fragments, "toolchains_aspects?", &propagated, "exec_groups?", &def.groups,
		"required_aspect_providers?", &def.aspectProviders, "requires?", &requires,
		"subrules?", &def.subrules,
		"attrs?", &fields, "required_providers?", &def.required, "provides?", &def.provides, "toolchains?", &def.toolchains); err != nil {
		return nil, err
	}
	if attrs != nil {
		if fn, ok := attrs.(starlark.Callable); ok {
			def.propagation = fn
		} else if err := def.attrs.Unpack(attrs); err != nil {
			return nil, fmt.Errorf("attr_aspects: %w", err)
		}
	}
	if fields != nil {
		schema, err := p.ruleFields(def.impl, fields, def.groups)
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
	if requires != nil {
		for item := range requires.Elements() {
			base, ok := item.(*aspect)
			if !ok {
				return nil, fmt.Errorf("expected aspect in requires, got %s", item.Type())
			}
			def.requires = append(def.requires, base)
		}
	}
	def.tools, _ = propagated.(starlark.Callable)
	var supported bool
	def.fragments, supported = parseFragments(fragments)
	// Unsupported options only matter on targets satisfying required_providers.
	switch {
	case def.tools == nil && propagated != nil && bool(propagated.Truth()):
		def.unsupported = "toolchains_aspects"
	case !supported:
		def.unsupported = "fragments"
	}
	return def, nil
}

func (a *analyzer) dependency(dep label, child target) *dependency {
	d := &dependency{label: dep, actual: child.actual, cfg: child.cfg, generator: child.generator, files: child.defaults, providers: child.providers}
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
	if len(child.programs) == 1 || len(child.runfiles)+len(child.links.paths) != 0 || child.defaultSet != nil || child.dataSet != nil {
		d.runtime = &dependencyRuntime{bin: a.binPrefix(), manifest: child.manifest(), links: child.links, defaults: child.defaultSet, data: child.dataSet}
		if len(child.programs) == 1 {
			d.runtime.program = child.programs[0]
		}
	}
	// These native rules expose their outputs only in data runfiles.
	// Avoid constructing a runfiles object for every source-only edge.
	d.outputsAsData = child.class == "genrule" || child.class == "filegroup"
	if child.class == "genrule" && len(child.programs) == 1 {
		d.fileTool = d.runtime.file(child.programs[0])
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

var emptyTags = func() *starlark.List {
	tags := starlark.NewList(nil)
	tags.Freeze()
	return tags
}()

func (r *rule) tagList() *starlark.List {
	if len(r.tags) == 0 {
		return emptyTags
	}
	slices.Sort(r.tags)
	return r.tags.list()
}

func (a *analyzer) aspectRule(l label, r *rule, scope aspectScope, kind string, result *aspectResult) (*starlarkstruct.Struct, error) {
	attrs := starlark.StringDict{"name": starlark.String(l.name)}
	files := fileAttributes{}
	var file, executable *starlarkstruct.Struct
	if r.executable || len(r.args) > 0 {
		attrs["args"] = r.args.list()
	}
	if r.custom != nil {
		maps.Copy(attrs, r.custom.values)
		files = r.custom.files
		file, executable = r.custom.file, r.custom.executable
	} else {
		attrs["tags"] = r.tagList()
		meta := a.metadataAttr()
		attrs[meta], files[meta] = emptyTags, nil
		inputs := map[string]stringList{"srcs": r.srcs, "data": r.data, "toolchains": r.templateDeps}
		switch {
		case r.cc != nil:
			inputs["deps"], inputs["hdrs"], inputs["textual_hdrs"] = r.cc.deps, r.cc.hdrs, r.cc.textual
			inputs["additional_linker_inputs"] = r.cc.linkerInputs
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
	// The underlying rule includes the private attributes of earlier
	// aspects on this path. Don't extend the rule's cached file map.
	sharedFiles := r.custom != nil
	for _, base := range scope.bases {
		file = mergeAspectFiles("file", file, base.file, attrs)
		executable = mergeAspectFiles("executable", executable, base.executable, attrs)
		for name, value := range base.attrs {
			if attrs[name] == nil {
				attrs[name] = value
				if sets, ok := base.files[name]; ok {
					if sharedFiles {
						files = maps.Clone(files)
						sharedFiles = false
					}
					files[name] = sets
				}
			}
		}
	}
	path := scope.path
	def := path[len(path)-1]
	result.propagate = def.attrs
	metadata := r.metadata
	if metadata != nil && (def.propagation != nil || slices.Contains(def.attrs, metadata.name) || slices.Contains(def.attrs, "*") || len(path) > 1) {
		if err := metadata.resolve(); err != nil {
			return nil, err
		}
		attrs[metadata.name] = metadata.targets
		files = maps.Clone(files)
		files[metadata.name] = metadata.files
		metadata = nil
	}
	if def.propagation != nil {
		// The callback sees Labels rather than configured Targets. Save its
		// selection for consumers of this aspect on the same base path.
		fields := make(starlark.StringDict, len(attrs))
		for name, v := range attrs {
			if _, ok := files[name]; ok {
				var err error
				v, err = aspectPath(nil).propagate(v)
				if err != nil {
					return nil, err
				}
			}
			fields[name] = record("attribute", starlark.StringDict{"value": v})
		}
		ctx := propagationContext(l, kind, fields)
		selected, err := starlark.Call(a.thread(l.String()), def.propagation, starlark.Tuple{ctx}, nil)
		if err != nil {
			return nil, err
		}
		if err := result.propagate.Unpack(selected); err != nil {
			return nil, fmt.Errorf("attr_aspects: %w", err)
		}
	}
	keys := result.propagate
	if len(path) > 1 || slices.Contains(keys, "*") {
		keys = files.AttrNames()
	}
	for _, name := range keys {
		if _, ok := files[name]; !ok {
			continue
		}
		edge := path
		if len(path) > 1 {
			edge = nil
			for i, layer := range path {
				selection := result.propagate
				if i < len(scope.bases) {
					selection = scope.bases[i].propagate
				}
				if slices.Contains(selection, name) || slices.Contains(selection, "*") {
					edge = edge.add(layer)
				}
			}
			if len(edge) == 0 {
				continue
			}
		}
		v, err := edge.propagate(attrs[name])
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
	if file == nil {
		file = record("file", nil)
	}
	if executable == nil {
		executable = record("executable", nil)
	}
	var ruleAttrs, ruleFiles starlark.HasAttrs = record("attr", attrs), &files
	if metadata != nil {
		ruleAttrs = &metadataView{ruleAttrs, metadata, false}
		ruleFiles = &metadataView{&files, metadata, true}
	}
	return record("rule", starlark.StringDict{
		"kind": starlark.String(kind), "attr": ruleAttrs, "files": ruleFiles, "toolchains": tools,
		"file": file, "executable": executable,
	}), nil
}

// A rule's own attribute wins even if it doesn't expose a single file.
// Share the original view unless a preceding aspect contributes a field.
func mergeAspectFiles(kind string, current, base *starlarkstruct.Struct, attrs starlark.StringDict) *starlarkstruct.Struct {
	if base == nil {
		return current
	}
	var merged starlark.StringDict
	for _, name := range base.AttrNames() {
		if attrs[name] != nil {
			continue
		}
		if merged == nil {
			merged = starlark.StringDict{}
			if current != nil {
				current.ToStringDict(merged)
			}
		}
		merged[name], _ = base.Attr(name)
	}
	if merged == nil {
		return current
	}
	return record(kind, merged)
}

func propagationContext(l label, kind string, attrs starlark.StringDict) starlark.Value {
	ctx := record("propagation_ctx", starlark.StringDict{
		"rule": record("rule", starlark.StringDict{
			"attr": record("attr", attrs), "kind": starlark.String(kind), "label": labelValue{l},
			"qualified_kind": record("qualified_kind", starlark.StringDict{"rule_name": starlark.String(kind)}),
		}),
	})
	ctx.Freeze()
	return ctx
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
	ctx := propagationContext(l, r.kind, starlark.StringDict{
		"tags":       record("attribute", starlark.StringDict{"value": r.tagList()}),
		"toolchains": record("attribute", starlark.StringDict{"value": starlark.NewList(labels)}),
	})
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
		if err := edge.applyAspects(aspectPath(nil).add(def)); err != nil {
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
func (path aspectPath) propagate(value starlark.Value) (starlark.Value, error) {
	switch v := value.(type) {
	case *dependency:
		if path == nil {
			return labelValue{v.label}, nil
		}
		if v.cfg == nil && v.generator == nil {
			return v, nil
		}
		edge := *v
		if err := edge.applyAspects(path); err != nil {
			return nil, fmt.Errorf("%s: %w", v.label, err)
		}
		return &edge, nil
	case *starlark.List:
		items := make([]starlark.Value, v.Len())
		for i := range items {
			item, err := path.propagate(v.Index(i))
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
				dep, err := path.propagate(item)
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

// Explicit requirements travel with their consumer, even across an
// attribute they would not have selected themselves. Keep dependency order
// and apply a shared requirement only once.
type aspectPath []*aspect

func (path aspectPath) add(def *aspect) aspectPath {
	if slices.Contains(path, def) {
		return path
	}
	for _, base := range def.requires {
		path = path.add(base)
	}
	return append(path, def)
}

// required_aspect_providers selects from earlier aspects already present
// on the edge. Only declared providers count, not incidental return values.
func (def *aspect) dependsOn(base *aspect) (bool, error) {
	if slices.Contains(def.requires, base) {
		return true, nil
	}
	if def.aspectProviders == nil || def.aspectProviders.Len() == 0 {
		return false, nil
	}
	return (target{}).satisfies(def.aspectProviders, base.provides)
}

type aspectResult struct {
	configuredFiles
	providers, attrs starlark.StringDict
	propagate        stringList
}

type aspectScope struct {
	path          aspectPath
	bases, direct []*aspectResult
}

// Only immediate dependencies contribute to the target argument. The full
// path contributes attributes to ctx.rule and controls further propagation.
func (path aspectPath) scope(results []*aspectResult) (aspectScope, error) {
	def := path[len(path)-1]
	if len(def.requires) == 0 && (def.aspectProviders == nil || def.aspectProviders.Len() == 0) {
		return aspectScope{path: path[len(path)-1:]}, nil
	}
	var scope aspectScope
	included := make([]bool, len(path))
	included[len(path)-1] = true
	for i := len(path) - 2; i >= 0; i-- {
		for j := len(path) - 1; j > i; j-- {
			if !included[j] {
				continue
			}
			match, err := path[j].dependsOn(path[i])
			if err != nil {
				return aspectScope{}, err
			}
			if match {
				included[i] = true
				if j == len(path)-1 {
					scope.direct = append(scope.direct, results[i])
				}
				break
			}
		}
	}
	slices.Reverse(scope.direct)
	for i, base := range path[:len(path)-1] {
		if included[i] {
			scope.path = append(scope.path, base)
			scope.bases = append(scope.bases, results[i])
		}
	}
	scope.path = append(scope.path, def)
	return scope, nil
}

func (d *dependency) applyAspects(path aspectPath) error {
	a := d.aspectConfig()
	if a == nil { // source file
		return nil
	}
	l := d.label
	if d.actual != nil {
		l = *d.actual
	}
	if d.generator != nil {
		// Visit the configured producer once across all of its outputs.
		// Only the aspect results cross back to the single-file edge.
		var selected aspectPath
		for _, def := range path {
			if def.generatingRules {
				selected = append(selected, def)
			}
		}
		if len(selected) == 0 {
			return nil
		}
		path = selected
		l.name = a.files[l.pkg].rules[l.name].name
	}
	child, ok := a.done[l]
	if !ok {
		return fmt.Errorf("missing configured aspect target %s", l)
	}
	r := a.files[l.pkg].rules[l.name]
	results := make([]*aspectResult, len(path))
	for i, def := range path {
		if def.required != nil && def.required.Len() != 0 {
			var match bool
			var err error
			if r.custom != nil {
				match, err = (target{}).satisfies(def.required, r.custom.provides)
			} else {
				match, err = child.satisfies(def.required, nil)
			}
			if err != nil {
				return err
			}
			if !match {
				// A skipped aspect still declares attributes, but must not
				// resolve tools or register actions on an ineligible target.
				empty := &aspectResult{propagate: def.attrs}
				for _, attr := range def.defaults {
					if attr.field.def != nil {
						if empty.attrs == nil {
							empty.attrs = starlark.StringDict{}
						}
						empty.attrs[attr.field.name] = attr.field.def
					}
				}
				results[i] = empty
				continue
			}
		}
		scope, err := path[:i+1].scope(results[:i])
		if err != nil {
			return err
		}
		results[i], err = a.aspectProviders(l, child, scope)
		if err != nil {
			return err
		}
	}
	return d.mergeAspects(results)
}

func (d *dependency) mergeAspects(results []*aspectResult) error {
	var merged starlark.StringDict
	for _, result := range results {
		for key, info := range result.providers {
			if merged == nil {
				merged = make(starlark.StringDict, len(d.providers)+len(result.providers))
				maps.Copy(merged, d.providers)
			}
			if groups, ok := merged[key].(*outputGroups); ok && key == "OutputGroupInfo" {
				info = groups.merge(info.(*outputGroups))
			} else if merged[key] != nil {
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
	name, bases string
	local       *aspect
}

// A diamond visits its shared subtree once per configuration, even when
// different packages loaded the same exported aspect independently.
func (a *analyzer) aspectProviders(l label, child target, scope aspectScope) (*aspectResult, error) {
	path := scope.path
	def := path[len(path)-1]
	key := aspectKey{label: l, name: def.key}
	for _, base := range path[:len(path)-1] {
		name := base.key
		if name == "" {
			name = fmt.Sprintf("%p", base)
		}
		key.bases += name + "\x00"
	}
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
		a.aspects = make(map[aspectKey]*aspectResult)
	}
	a.aspects[key] = nil
	r := a.files[l.pkg].rules[l.name]
	dep := a.dependency(l, child)
	if err := dep.mergeAspects(scope.direct); err != nil {
		return nil, err
	}
	value := &aspectResult{}
	underlying, err := a.aspectRule(l, r, scope, child.class, value)
	if err != nil {
		return nil, err
	}
	actions := ruleActions{analyzer: a, owner: l}
	thread := a.thread(l.String())
	ctx := &ruleContext{
		rule: underlying, actions: &actions,
		fragments: def.fragments,
	}
	// ctx.rule holds the visited target; ctx.attr and ctx.toolchains belong
	// to the aspect and resolve relative to the aspect's defining package.
	if len(def.defaults) == 0 && len(def.toolchains) == 0 && def.groups.declared == nil {
		ctx.attr, ctx.file = record("attr", nil), record("file", nil)
		ctx.executable, ctx.toolchains = record("executable", nil), emptyDict
	} else {
		params := &rule{name: l.name, custom: &customRule{
			defPkg: def.defPkg, toolchains: def.toolchains, groups: def.groups, deferred: def.defaults,
			values: starlark.StringDict{}, inputs: map[string]inputAttr{},
		}}
		if _, err := a.configureContext(thread, l, params, ctx); err != nil {
			return nil, err
		}
		value.attrs, value.configuredFiles = params.custom.values, ctx.configuredFiles
	}
	if err := def.subrules.configure(thread, ctx); err != nil {
		return nil, err
	}
	result, err := starlark.Call(thread, def.impl, starlark.Tuple{dep, ctx}, nil)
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
	value.providers = extra.providers
	a.aspects[key] = value
	return value, nil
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

// Each package can evaluate the defining module separately. A provider's
// exported identity, like its hash, is independent of that evaluation.
func (p *provider) CompareSameType(op syntax.Token, other starlark.Value, _ int) (bool, error) {
	q, ok := other.(*provider)
	equal := ok && (p == q || p.key != "" && p.key == q.key)
	switch op {
	case syntax.EQL:
		return equal, nil
	case syntax.NEQ:
		return !equal, nil
	default:
		return false, fmt.Errorf("providers do not support %s", op)
	}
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
	if p.key == "AnalysisTestResultInfo" {
		var success bool
		var message string
		if err := starlark.UnpackArgs(p.Name(), args, kwargs, "success", &success, "message", &message); err != nil {
			return nil, err
		}
		return starlarkstruct.FromStringDict(p, starlark.StringDict{"success": starlark.Bool(success), "message": starlark.String(message)}), nil
	}
	if p == actionsProvider {
		return nil, fmt.Errorf("Actions cannot be constructed directly")
	}
	if p == runEnvironmentInfo {
		return newRunEnvironment(nil, nil, args, kwargs)
	}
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

// A rule consumes validations on its configured edges, including aspects
// attached there. Propagated aspects must explicitly forward their groups.
func (a *analyzer) materializeValidations(providers starlark.StringDict) {
	if groups, ok := providers["OutputGroupInfo"].(*outputGroups); ok && !a.isExec() {
		if checks, ok := groups.groups["_validation"].(*fileSet); ok {
			a.materializeFiles(checks.appendNames(nil))
		}
	}
}

func (g *outputGroups) merge(other *outputGroups) *outputGroups {
	groups := maps.Clone(g.groups)
	for name, value := range other.groups {
		if prev, ok := groups[name].(*fileSet); ok && bool(prev.Truth()) {
			next := value.(*fileSet)
			if !next.Truth() {
				continue
			}
			value = &fileSet{transitive: []*fileSet{prev, next}}
		}
		groups[name] = value
	}
	return &outputGroups{g.ctor, groups}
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
	// Targets are identity keys. Embedding labelValue would also promote
	// Label.Cmp and conflate split configurations of the same label.
	label
	actual        *label
	cfg           *analyzer
	generator     *analyzer
	files         *fileSet
	fileTool      *ruleFile
	providers     starlark.StringDict
	runtime       *dependencyRuntime
	outputsAsData bool
}

func (d *dependency) aspectConfig() *analyzer {
	if d.generator != nil {
		return d.generator
	}
	return d.cfg
}

type dependencyRuntime struct {
	bin, program   string
	links          runfileLinks
	manifest       runfileManifest
	defaults, data *ruleRunfiles
}

func (r *dependencyRuntime) file(name string) *ruleFile {
	rel, _ := relativeFile(name, r.bin)
	return &ruleFile{name: name, short: shortPath(rel)}
}

func (d *dependency) defaultRunfiles() *ruleRunfiles {
	return d.runfiles(false)
}

func (d *dependency) runfiles(data bool) *ruleRunfiles {
	if data && d.runtime != nil && d.runtime.data != nil {
		return d.runtime.data
	}
	files := new(fileSet)
	result := runfilesValue(files)
	if data && d.outputsAsData {
		files.transitive = []*fileSet{d.files}
	}
	if d.fileTool != nil && d.runtime != nil && d.runtime.program != "" {
		return result
	}
	if r := d.runtime; r != nil {
		if r.defaults != nil {
			// Keep merged library runfiles as a DAG until an executable or
			// native consumer needs the paths.
			files.transitive = []*fileSet{r.defaults.files}
			result.links = r.defaults.links
			result.pythonInits, result.noLegacy = r.defaults.pythonInits, r.defaults.noLegacy
		} else {
			result.links = r.links
			if !d.outputsAsData {
				files.transitive = []*fileSet{d.files}
			}
			for _, name := range r.manifest.Files {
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
	starlark.HasAttrs
	dep *dependency
}

func (*filesToRun) Type() string { return "FilesToRunProvider" }

// Keep manifest generation off the hot path for tools which only need
// the executable. Multiple consumers may request the same file.
func (f *filesToRun) Attr(name string) (starlark.Value, error) {
	d := f.dep
	if (name != "repo_mapping_manifest" && name != "runfiles_manifest") || d.fileTool != nil || d.runtime == nil || d.runtime.program == "" || d.cfg == nil {
		return f.HasAttrs.Attr(name)
	}
	a := d.cfg
	workspace, err := a.graph.workspace()
	if err != nil {
		return nil, err
	}
	owner := d.label
	if d.actual != nil {
		owner = *d.actual
	}
	if a.manifests == nil {
		a.manifests = make(map[string]*ruleFile)
	}
	var mapping *ruleFile
	if workspace == "_main" {
		path := d.runtime.program + ".repo_mapping"
		mapping = a.manifests[path]
		if mapping == nil {
			text, err := a.repoMapping(owner, d.defaultRunfiles())
			if err != nil {
				return nil, err
			}
			if err := a.deferAction(action{Outputs: []string{path}, Text: &textAction{Content: text}}); err != nil {
				return nil, err
			}
			mapping = d.runtime.file(path)
			mapping.owner = owner
			a.manifests[path] = mapping
		}
	}
	if name == "repo_mapping_manifest" {
		if mapping == nil {
			return starlark.None, nil
		}
		return mapping, nil
	}
	return a.runfilesManifest(owner, workspace, d.runtime, mapping)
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
	}
	if d.outputsAsData || d.runtime != nil && d.runtime.data != nil {
		data = d.runfiles(true)
	}
	tool := starlark.StringDict{
		"executable": executable, "repo_mapping_manifest": starlark.None,
		"runfiles_manifest": starlark.None,
	}
	return record("DefaultInfo", starlark.StringDict{
		"files": d.files, "default_runfiles": files, "data_runfiles": data,
		"files_to_run": &filesToRun{record("FilesToRunProvider", tool), d},
	})
}

func (*dependency) Type() string            { return "Target" }
func (*dependency) Freeze()                 {}
func (*dependency) Truth() starlark.Bool    { return true }
func (d *dependency) String() string        { return labelValue{d.label}.String() }
func (d *dependency) Hash() (uint32, error) { return labelValue{d.label}.Hash() }

func (d *dependency) AttrNames() []string {
	names := []string{"data_runfiles", "default_runfiles", "files", "files_to_run", "label"}
	if d.cfg != nil {
		names = append(names, "actions")
	}
	return names
}
func (d *dependency) Attr(name string) (starlark.Value, error) {
	switch name {
	case "actions":
		if info, ok := d.providers[actionsProvider.key].(*actionsInfo); ok {
			return info.actions, nil
		}
		if d.cfg != nil {
			return d.targetActions()
		}
	case "files":
		return d.files, nil
	case "label":
		if d.generator != nil && d.actual != nil {
			return labelValue{*d.actual}, nil
		}
		return labelValue{d.label}, nil
	case "default_runfiles":
		return d.defaultRunfiles(), nil
	case "data_runfiles":
		return d.runfiles(true), nil
	case "files_to_run":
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

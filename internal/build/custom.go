package build

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Keep rule implementation functions in analysis only. The reusable graph
// contains ordinary actions with fully resolved, workspace-relative paths.
type customRule struct {
	configuredFiles
	testable     bool
	analysisTest bool
	registered   []registeredAction
	fragments    ruleFragments
	features     featureRequests
	class        string
	defPkg       string
	cfg          *transition
	incoming     *ruleTransition
	setting      starlark.Value
	toolchains   toolchainRequirements
	defExec      execConstraintList
	groups       execGroups
	subrules     subruleList
	provides     *starlark.List
	impl         starlark.Callable
	values       starlark.StringDict
	inputs       map[string]inputAttr
	outputs      map[string][]string
	deferred     []pendingAttr
}

// A rule declaration belongs to one incoming configuration. All its
// consumers (including references to its outputs) share one transition.
type ruleTransition struct {
	attrs  starlark.StringDict
	result *analyzer
}

type pendingAttr struct {
	field *ruleField
	value starlark.Value
}

// Decode the attribute schema once per rule definition, not per target.
type ruleField struct {
	allowRules  stringList
	cfg         *transition
	name, kind  string
	def         starlark.Value
	exec        bool
	single      bool
	sortLabels  bool
	skipOutputs bool
	required    *starlark.List
	allowed     *starlark.List
	compute     *starlark.Function
	nonempty    bool
	extensions  stringList
	aspects     aspectPath
	unsupported string
}

type inputAttr struct {
	allowRules  stringList
	aspects     aspectPath
	extensions  stringList
	cfg         *transition
	kind        string
	labels      []starlark.Value
	aliases     []starlark.Value // string keys or values in label order
	exec        bool
	single      bool
	sortLabels  bool
	skipOutputs bool
	required    *starlark.List
}

// Bazel checks each label separately. A filegroup with one matching
// output still contributes all of its files to the attribute.
func (in *inputAttr) acceptsFiles(d *dependency) bool {
	// SKIP_ANALYSIS_TIME_FILETYPE_CHECK applies to a rule's output set,
	// not to direct references to source or generated file labels.
	if in.skipOutputs && d.cfg != nil {
		return true
	}
	if len(in.extensions) == 0 {
		return in.extensions == nil || d.cfg != nil
	}
	for _, item := range d.files.flatten() {
		for _, ext := range in.extensions {
			if strings.HasSuffix(item.(*ruleFile).name, ext) {
				return true
			}
		}
	}
	return false
}

// Label(":tool") is relative to the defining .bzl package. Plain strings
// supplied by a caller are relative to the consuming BUILD package.
type labelValue struct{ label }

func (labelValue) Type() string { return "Label" }
func (v labelValue) String() string {
	repo, pkg := splitRepository(v.pkg)
	return "@@" + repo + "//" + pkg + ":" + v.name
}
func (labelValue) Freeze()                 {}
func (labelValue) Truth() starlark.Bool    { return true }
func (v labelValue) Hash() (uint32, error) { return starlark.String(v.String()).Hash() }
func (v labelValue) Cmp(other starlark.Value, _ int) (int, error) {
	return compareLabels(v.label, other.(labelValue).label), nil
}

func compareLabels(v, w label) int {
	if v.pkg == w.pkg {
		return strings.Compare(v.name, w.name)
	}
	// Compare package identifiers before target names. Sorting rendered
	// labels would put //foo/sub:x before //foo:y and mix in external/.
	vr, vp := splitRepository(v.pkg)
	wr, wp := splitRepository(w.pkg)
	return cmp.Or(strings.Compare(vr, wr), strings.Compare(vp, wp))
}

func (labelValue) AttrNames() []string {
	return []string{"name", "package", "relative", "repo_name", "same_package_label", "workspace_name", "workspace_root"}
}
func (v labelValue) Attr(name string) (starlark.Value, error) {
	switch name {
	case "relative":
		return starlark.NewBuiltin(name, v.relative), nil
	case "same_package_label":
		return starlark.NewBuiltin(name, func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var target string
			if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "target_name", &target); err != nil {
				return nil, err
			}
			if !validTargetName(target) {
				return nil, fmt.Errorf("invalid target name %q", target)
			}
			return labelValue{label{v.pkg, target}}, nil
		}), nil
	case "name":
		return starlark.String(v.name), nil
	case "package":
		_, pkg := splitRepository(v.pkg)
		return starlark.String(pkg), nil
	case "repo_name", "workspace_name":
		repo, _ := splitRepository(v.pkg)
		return starlark.String(repo), nil
	case "workspace_root":
		repo, _ := splitRepository(v.pkg)
		if repo != "" {
			return starlark.String("external/" + repo), nil
		}
		return starlark.String(""), nil
	}
	return nil, nil
}

func (v labelValue) relative(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var text string
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "relName", &text); err != nil {
		return nil, err
	}
	// Package-relative and // labels inherit the receiver's repository.
	// Explicit @ names instead use the calling .bzl's repository mapping.
	pkg := v.pkg
	if strings.HasPrefix(text, "@") && thread.CallStackDepth() > 1 {
		pkg = path.Dir(thread.CallFrame(1).Pos.Filename())
		if pkg == "." {
			pkg = ""
		}
	}
	a := thread.Local("analyzer").(*analyzer)
	l, err := a.parseLabelMode(pkg, text, true)
	if p, ok := thread.Local("loader").(*loader); ok && err == nil {
		p.trackLabel(thread, pkg, text, l)
	}
	return labelValue{l}, err
}

// A macro or aspect factory can run in another module's loading thread.
// Resolve its labels in the .bzl file containing the call.
func (p *loader) definingPackage(thread *starlark.Thread) string {
	if thread.CallStackDepth() > 1 {
		if from, ok := p.a.modulePkgs[thread.CallFrame(1).Pos.Filename()]; ok {
			return from
		}
	}
	pkg, _ := thread.Local("package").(string)
	return pkg
}

func (p *loader) labelValue(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var text string
	if err := starlark.UnpackArgs("Label", args, kwargs, "label_string", &text); err != nil {
		return nil, err
	}
	pkg := p.definingPackage(thread)
	l, err := p.a.parseLabelMode(pkg, text, true)
	if err == nil {
		p.trackLabel(thread, pkg, text, l)
	}
	return labelValue{l}, err
}

func (p *loader) trackLabel(thread *starlark.Thread, pkg, text string, l label) {
	if p.httpRules != nil {
		if work, ok := thread.Local("repository").(*repoWork); ok {
			work.inputs.Labels = append(work.inputs.Labels, repoLabel{pkg, text, l.String()})
		} else if p.repoCode == "" {
			p.repoLabels = append(p.repoLabels, l.String())
		}
	}
}

func record(kind string, fields starlark.StringDict) *starlarkstruct.Struct {
	return starlarkstruct.FromStringDict(starlark.String(kind), fields)
}

var attributes = func() starlark.Value {
	fields := starlark.StringDict{}
	for _, kind := range []string{"label", "label_list", "label_keyed_string_dict", "string_keyed_label_dict", "string", "string_dict", "string_list_dict", "string_list", "int", "int_list", "bool", "output", "output_list"} {
		labelAttr := kind == "label" || kind == "label_list" || kind == "label_keyed_string_dict" || kind == "string_keyed_label_dict"
		fields[kind] = starlark.NewBuiltin(kind, func(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var doc string
			var mandatory, executable bool
			configurable := true
			allowEmpty := true
			var single starlark.Value = starlark.False
			var allowFiles starlark.Value
			var required, aspects *starlark.List
			var flags stringList
			var allowRules *starlark.List
			var allowed *starlark.List
			var cfg starlark.Value
			var def starlark.Value
			params := []any{"doc?", &doc, "mandatory?", &mandatory, "configurable?", &configurable}
			if strings.HasSuffix(kind, "_list") || strings.HasSuffix(kind, "_dict") {
				params = append(params, "allow_empty?", &allowEmpty)
			}
			if kind == "string" || kind == "int" {
				params = append(params, "values?", &allowed)
			}
			if kind == "label" {
				params = append(params, "allow_single_file?", &single, "executable?", &executable)
			}
			if labelAttr {
				params = append(params, "allow_files?", &allowFiles, "cfg?", &cfg, "providers?", &required, "aspects?", &aspects)
				params = append(params, "flags?", &flags, "allow_rules??", &allowRules)
			}
			if kind != "output" && kind != "output_list" {
				params = append(params, "default?", &def)
			}
			if err := starlark.UnpackArgs("attr."+kind, args, kwargs, params...); err != nil {
				return nil, err
			}
			if kind == "bool" && def != nil {
				if _, ok := def.(starlark.Bool); !ok {
					return nil, fmt.Errorf("attr.bool: default must be a bool, got %s", def.Type())
				}
			}
			attrKind := kind
			tr, _ := cfg.(*transition)
			mode, _ := starlark.AsString(cfg)
			group, ok := cfg.(*starlarkstruct.Struct)
			namedGroup := ok && group.Constructor() == starlark.String("exec_transition")
			if cfg != nil && tr == nil && !namedGroup && mode != "exec" && mode != "target" {
				return nil, fmt.Errorf("unsupported configuration %s", cfg)
			}
			if executable {
				if cfg == nil {
					return nil, fmt.Errorf("executable label requires cfg='exec' or 'target'")
				}
				attrKind = "executable"
			} else if kind == "label" && single == starlark.False {
				attrKind = "files"
			}
			if single.Type() != "bool" && single.Type() != "list" {
				return nil, fmt.Errorf("expected bool or list for allow_single_file")
			}
			if def == nil {
				switch kind {
				case "bool":
					def = starlark.False
				case "int":
					def = starlark.MakeInt(0)
				case "string":
					def = starlark.String("")
				case "string_dict", "string_list_dict", "label_keyed_string_dict", "string_keyed_label_dict":
					def = starlark.NewDict(0)
				case "output_list", "label_list", "string_list", "int_list":
					def = starlark.NewList(nil)
				default:
					def = starlark.None
				}
			}
			fields := starlark.StringDict{"kind": starlark.String(attrKind), "mandatory": starlark.Bool(mandatory), "default": def, "exec": starlark.Bool(mode == "exec")}
			if executable && single != starlark.False {
				fields["single"] = starlark.True
			}
			if !configurable {
				fields["configurable"] = starlark.False
			}
			if labelAttr {
				pkg, _ := thread.Local("package").(string)
				if p, ok := thread.Local("loader").(*loader); ok {
					pkg = p.definingPackage(thread)
				}
				fields["default_package"] = starlark.String(pkg)
			}
			if namedGroup {
				fields["exec_group"] = group
			}
			if !allowEmpty {
				fields["nonempty"] = starlark.True
			}
			if tr != nil {
				fields["transition"] = tr
			}
			if allowed != nil && allowed.Len() > 0 {
				for item := range allowed.Elements() {
					if item.Type() != kind {
						return nil, fmt.Errorf("attr.%s: invalid allowed value %s", kind, item)
					}
				}
				fields["values"] = allowed
			}
			if required != nil {
				fields["providers"] = required
			}
			if allowRules != nil {
				fields["allow_rules"] = allowRules
			}
			for _, flag := range flags {
				switch flag {
				case "SKIP_CONSTRAINTS_OVERRIDE", "DIRECT_COMPILE_TIME_INPUT":
					// Metadata for constraint overrides and --compile_one_dependency.
				case "ORDER_INDEPENDENT":
					fields["ordered_by_label"] = starlark.True
				case "SKIP_ANALYSIS_TIME_FILETYPE_CHECK":
					fields["skip_output_check"] = starlark.True
				default:
					fields["flags"] = starlark.True
				}
			}
			if aspects != nil && aspects.Len() > 0 {
				fields["aspects"] = aspects
			}
			if _, ok := allowFiles.(*starlark.List); ok {
				fields["extensions"] = allowFiles
			} else if allowFiles != nil && allowFiles.Type() != "bool" {
				return nil, fmt.Errorf("expected bool or list for allow_files")
			}
			if single.Type() == "list" {
				fields["extensions"] = single
			}
			return record("attribute", fields), nil
		})
	}
	return record("attr", fields)
}()

// Bazel accepts tuples for list attributes but exposes lists to the
// implementation. Copy the elements so a macro cannot mutate the tuple.
func listAttribute(v starlark.Value) starlark.Value {
	if tuple, ok := v.(starlark.Tuple); ok {
		return starlark.NewList(slices.Clone(tuple))
	}
	return v
}

func stringDictAttr(name, kind string, val starlark.Value) (*starlark.Dict, error) {
	dict, ok := val.(*starlark.Dict)
	if !ok {
		return nil, fmt.Errorf("%s must be a dictionary", name)
	}
	out := starlark.NewDict(dict.Len())
	for _, item := range dict.Items() {
		if _, ok := starlark.AsString(item[0]); !ok {
			return nil, fmt.Errorf("%s requires string keys", name)
		}
		v := item[1]
		if kind == "string_list_dict" {
			v = listAttribute(v)
			var list stringList
			if err := list.Unpack(v); err != nil {
				return nil, fmt.Errorf("%s[%s]: %w", name, item[0], err)
			}
		} else if _, ok := starlark.AsString(v); !ok {
			return nil, fmt.Errorf("%s must map strings to strings", name)
		}
		if err := out.SetKey(item[0], v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func checkAllowed(name string, val starlark.Value, allowed *starlark.List) error {
	for item := range allowed.Elements() {
		if equal, _ := starlark.Equal(val, item); equal {
			return nil
		}
	}
	return fmt.Errorf("%s: got %s, expected one of %s", name, val, allowed)
}

func (p *loader) ruleFields(impl starlark.Callable, attrs *starlark.Dict, groups execGroups) ([]ruleField, error) {
	fields := make([]ruleField, 0, attrs.Len())
	var computed []ruleField
	for _, pair := range attrs.Items() {
		name, ok := starlark.AsString(pair[0])
		attr, valid := pair[1].(*starlarkstruct.Struct)
		if !ok || name == "" || !valid || attr.Constructor() != starlark.String("attribute") {
			return nil, fmt.Errorf("invalid rule attribute %s", pair[0])
		}
		kind, _ := attr.Attr("kind")
		exec, _ := attr.Attr("exec")
		f := ruleField{name: name, kind: string(kind.(starlark.String)), exec: bool(exec.Truth())}
		if f.kind == "executable" {
			single, _ := attr.Attr("single")
			f.single = single != nil
		}
		if v, _ := attr.Attr("nonempty"); v != nil {
			f.nonempty = true
		}
		if v, _ := attr.Attr("extensions"); v != nil {
			if err := f.extensions.Unpack(v); err != nil {
				return nil, err
			}
		}
		if tr, _ := attr.Attr("transition"); tr != nil {
			f.cfg = tr.(*transition)
		}
		if allowed, _ := attr.Attr("values"); allowed != nil {
			f.allowed = allowed.(*starlark.List)
		}
		if providers, _ := attr.Attr("providers"); providers != nil {
			f.required = providers.(*starlark.List)
		}
		if v, _ := attr.Attr("aspects"); v != nil {
			for item := range v.(*starlark.List).Elements() {
				def, ok := item.(*aspect)
				if !ok {
					return nil, fmt.Errorf("invalid aspect %s", item)
				}
				f.aspects = f.aspects.add(def)
			}
		}
		if rules, _ := attr.Attr("allow_rules"); rules != nil {
			if err := f.allowRules.Unpack(rules); err != nil {
				return nil, err
			}
		}
		if v, _ := attr.Attr("flags"); v != nil {
			f.unsupported = "flags"
		}
		if v, _ := attr.Attr("ordered_by_label"); v != nil {
			if f.kind != "label_list" {
				f.unsupported = "ORDER_INDEPENDENT on " + f.kind
			}
			f.sortLabels = true
		}
		if v, _ := attr.Attr("skip_output_check"); v != nil {
			f.skipOutputs = true
		}
		if v, _ := attr.Attr("exec_group"); v != nil {
			key, _ := v.(*starlarkstruct.Struct).Attr("group")
			group, _ := starlark.AsString(key)
			if !hasExecGroup(groups.declared, group) {
				return nil, fmt.Errorf("%s: unknown execution group %q", name, group)
			}
			f.exec = true
		}
		required, _ := attr.Attr("mandatory")
		if !required.Truth() {
			f.def, _ = attr.Attr("default")
			// Resolve literal defaults once, relative to the .bzl declaring
			// the attribute. Explicit values still use the caller's package.
			switch f.def.(type) {
			case starlark.String, *starlark.List, *starlark.Dict:
				origin, _ := attr.Attr("default_package")
				if origin == nil || !f.def.Truth() {
					break
				}
				from, _ := starlark.AsString(origin)
				var err error
				f.def, err = p.a.typedAttribute(from, impl.Name(), name, attr, f.def)
				if err != nil {
					return nil, err
				}
			}
			if v, ok := f.def.(*starlarkstruct.Struct); ok && v.Constructor() == starlark.String("configuration_field") {
				fragment, _ := v.Attr("fragment")
				field, _ := v.Attr("name")
				if fragment == starlark.String("apple") && field == starlark.String("xcode_config_label") {
					if _, err := p.a.resolver(); err != nil {
						return nil, err
					}
					f.def = labelValue{p.a.hostXcodes()}
				} else if fragment == starlark.String("cpp") && unsetCppLabel(field) ||
					fragment == starlark.String("coverage") && field == starlark.String("output_generator") {
					f.def = starlark.None
				} else {
					f.unsupported = "configuration_field"
				}
			}
		}
		if name == "_allowlist_function_transition" {
			// Bazel checks the package and target name, not the repository.
			// rules_rust supplies its own package_group at this path.
			l, ok := f.def.(labelValue)
			repo, pkg := splitRepository(l.pkg)
			if !ok || f.kind != "files" || pkg != "tools/allowlists/function_transition_allowlist" || l.name != "function_transition_allowlist" {
				return nil, fmt.Errorf("expected Bazel's function transition allowlist")
			}
			if repo == "bazel_tools" {
				continue
			}
		}
		if fn, ok := f.def.(*starlark.Function); ok {
			if !strings.HasPrefix(name, "_") || (f.kind != "label" && f.kind != "files" && f.kind != "executable" && f.kind != "label_list") {
				return nil, fmt.Errorf("%s: computed defaults require a private label or label_list", name)
			}
			if fn.HasVarargs() || fn.HasKwargs() || fn.NumKwonlyParams() != 0 {
				return nil, fmt.Errorf("%s: expected named attribute parameters", name)
			}
			f.compute = fn
			computed = append(computed, f)
			continue
		}
		fields = append(fields, f)
	}
	// Computed defaults see the configured attribute values, before labels
	// turn into Targets. Declaration order must not affect the selected deps.
	return append(fields, computed...), nil
}

func (p *loader) defineRule(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var impl starlark.Callable
	var attrs *starlark.Dict
	var doc string
	var genfiles, executable, test, analysisTest, skylarkTestable bool
	var provides *starlark.List
	var toolchains toolchainRequirements
	var fragments stringList
	var execConstraints execConstraintList
	var cfg *transition
	var setting *settingType
	var initializer starlark.Callable
	var subrules subruleList
	var groups execGroups
	var outputs starlark.Value
	if err := starlark.UnpackArgs("rule", args, kwargs, "implementation", &impl, "attrs?", &attrs, "doc?", &doc,
		"initializer??", &initializer, "exec_groups?", &groups, "exec_compatible_with?", &execConstraints, "outputs?", &outputs, "subrules?", &subrules,
		"cfg??", &cfg, "build_setting?", &setting, "_skylark_testable?", &skylarkTestable,
		"output_to_genfiles?", &genfiles, "toolchains?", &toolchains, "fragments?", &fragments,
		"executable?", &executable, "test?", &test, "analysis_test?", &analysisTest, "provides?", &provides); err != nil {
		return nil, err
	}
	test = test || analysisTest
	implicit, ok := outputs.(*starlark.Dict)
	callback, _ := outputs.(*starlark.Function)
	if outputs != nil && !ok && callback == nil || cfg != nil && cfg != noneTransition && cfg.impl == nil {
		return starlark.NewBuiltin(impl.Name(), p.unsupportedRule), nil
	}
	if attrs == nil {
		attrs = starlark.NewDict(0)
	}
	if test {
		// Unlike size and timeout, shard_count is configurable. Use the
		// ordinary attribute path so selects follow the rule transition.
		const key = starlark.String("shard_count")
		if _, exists, _ := attrs.Get(key); exists {
			return nil, fmt.Errorf("rule: cannot override built-in attribute shard_count")
		}
		attrs = attrs.Union(emptyDict)
		attrs.SetKey(key, record("attribute", starlark.StringDict{
			"kind": starlark.String("int"), "default": starlark.MakeInt(-1),
			"mandatory": starlark.False, "exec": starlark.False,
		}))
	}
	if test && !hasExecGroup(groups.declared, "test") {
		// Tests have a separate runner group even without explicit exec_groups.
		if groups.declared == nil {
			groups.declared = starlark.NewDict(1)
		}
		group := &execGroup{Struct: record("exec_group", nil)}
		if strings.HasPrefix(p.a.bazelVersion, "9.") {
			group.types = toolchainRequirements{{name: labelValue{testToolchainType}, mandatory: true}}
		}
		groups.declared.SetKey(starlark.String("test"), group)
	}
	defPkg := p.definingPackage(thread)
	fields, err := p.ruleFields(impl, attrs, groups)
	if err != nil {
		return nil, err
	}
	var init *ruleInitializer
	if initializer != nil {
		init = &ruleInitializer{initializer, fields, attrs, make(map[string]int, len(fields))}
		for i := range fields {
			if !strings.HasPrefix(fields[i].name, "_") {
				init.index[fields[i].name] = i
			}
		}
	}
	if callback != nil && (callback.HasKwargs() || callback.HasVarargs() || callback.NumKwonlyParams() != 0) {
		return nil, fmt.Errorf("outputs: expected named attribute parameters")
	}
	templates, err := outputTemplates(implicit, attrs)
	if err != nil {
		return nil, err
	}
	// The common toolchains attribute exposes configured provider targets
	// on ctx.attr, separate from toolchain types declared by rule().
	_, declaresTools, _ := attrs.Get(starlark.String("toolchains"))
	requested, supported := parseFragments(fragments)
	// Legacy macros pass metadata via **kwargs using Bazel's native $
	// spelling. Don't add every private attribute to every call's argument
	// list. Computed dependencies and transition allowlists stay implicit.
	var private map[string]int
	for i, f := range fields {
		if strings.HasPrefix(f.name, "_") && f.compute == nil && f.name != "_allowlist_function_transition" {
			if private == nil {
				private = make(map[string]int)
			}
			private["$"+f.name[1:]] = i
		}
	}
	ruleFn := starlark.NewBuiltin(impl.Name(), func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) != 0 {
			return nil, fmt.Errorf("rules require named arguments")
		}
		c := &customRule{defPkg: defPkg, impl: impl, cfg: cfg, toolchains: toolchains, groups: groups, provides: provides, values: starlark.StringDict{}, inputs: map[string]inputAttr{}}
		c.class = p.ruleNames[fn]
		c.testable = skylarkTestable
		c.analysisTest = analysisTest
		c.subrules = subrules
		p, err := buildCaller(thread, fn)
		if err != nil {
			return nil, err
		}
		r := &rule{kind: "custom", custom: c, visibility: p.visibility, executable: executable || test}
		if test {
			r.kind = "custom_test"
		}
		var testonly, properties starlark.Value
		var deprecation string
		var features, environments stringList
		metadata := p.metadata
		params := make([]any, 0, 10+2*len(fields))
		params = append(params, "name", &r.name, "visibility??", (*labelList)(&r.visibility), "tags??", &r.tags, "testonly??", &testonly, "applicable_licenses??", &metadata, "package_metadata??", &metadata)
		params = append(params, "deprecation?", &deprecation, "compatible_with?", &environments, "exec_compatible_with?", (*labelList)(&r.execConstraints),
			"target_compatible_with?", (*labelList)(&r.targetConstraints), "features?", &features, "exec_properties?", &properties)
		scope := "universal"
		if setting != nil {
			var help string
			params = append(params, "build_setting_default", &c.setting, "scope?", &scope, "help?", &help)
		}
		if r.executable {
			params = append(params, "args?", &r.args)
		}
		size, timeout := "medium", ""
		var flaky, local bool
		if test {
			params = append(params, "size??", &size, "timeout??", &timeout, "flaky??", &flaky, "local??", &local)
		}
		values := make([]starlark.Value, len(fields))
		for i, f := range fields {
			if !strings.HasPrefix(f.name, "_") {
				params = append(params, f.name+"??", &values[i])
			}
		}
		// Built-in attributes such as args are unpacked directly, unlike
		// user fields which keep selects until after the incoming transition.
		for _, pair := range kwargs {
			if key := string(pair[0].(starlark.String)); strings.HasPrefix(key, "$") {
				if i, ok := private[key]; ok {
					params = append(params, key+"??", &values[i])
					continue
				}
			}
			if !declaresTools && pair[0] == starlark.String("toolchains") {
				// Avoid creating an empty input edge for every custom rule.
				params = append(params, "toolchains??", (*labelList)(&r.templateDeps))
			}
			if expr, ok := pair[1].(*selectExpr); ok {
				if _, custom, _ := attrs.Get(pair[0]); !custom {
					v, err := expr.resolve(p)
					if err != nil {
						return p.deferRule(fn, kwargs, err)
					}
					pair[1] = v
				}
			}
		}
		if err := starlark.UnpackArgs(fn.Name(), args, omitNone(kwargs), params...); err != nil {
			return nil, err
		}
		if init != nil {
			if err := init.apply(p, thread, r, values); err != nil {
				return nil, err
			}
		}
		if callback != nil || len(templates) != 0 {
			input := outputAttrs{p, r, fields, values}
			if err := input.declare(thread, callback, attrs, templates); err != nil {
				return nil, err
			}
		}
		c.values[p.a.metadataAttr()] = emptyTags
		r.metadata = p.metadataEdge(metadata)
		if r.templateDeps != nil {
			if err := r.bindAttr(p, &ruleField{name: "toolchains", kind: "label_list"}, r.templateDeps.list()); err != nil {
				return nil, err
			}
		}
		// Execution properties describe remote scheduling. Local actions
		// inherit no environment variables from them.
		c.values["exec_properties"] = emptyDict
		c.values["deprecation"] = starlark.String(deprecation)
		c.values["tags"] = r.tagList()
		if properties != nil {
			dict, err := stringDictAttr("exec_properties", "string_dict", properties)
			if err != nil {
				return nil, err
			}
			c.values["exec_properties"] = dict
		}
		// A toolchain registration package may also declare unrelated
		// validation targets. Only requested targets need their fragments.
		if !supported {
			r.selectErr = fmt.Errorf("unsupported rule fragments %v", fragments)
			return p.addRule(r)
		}
		c.fragments = requested
		if r.executable {
			c.values["testonly"] = starlark.Bool(test || testonly != nil && bool(testonly.Truth()))
		}
		if test {
			if timeout == "" {
				timeout = map[string]string{"small": "short", "medium": "moderate", "large": "long", "enormous": "eternal"}[size]
			}
			c.values["size"], c.values["timeout"] = starlark.String(size), starlark.String(timeout)
			c.values["flaky"], c.values["local"] = starlark.Bool(flaky), starlark.Bool(local)
		}
		// A constraint can be an alias declared later in this package.
		// Keep rule() labels in their defining repository's mapping.
		c.defExec = execConstraints
		if len(environments) > 0 {
			r.selectErr = fmt.Errorf("incompatible rule constraints")
		} else if requests, err := parseFeatures(features); err != nil {
			r.selectErr = err
		} else {
			c.features = requests
		}
		// Target-scoped settings start from their declaration defaults in
		// the separate exec configuration.
		if scope != "universal" && scope != "target" {
			return nil, fmt.Errorf("unsupported build setting scope %q", scope)
		}
		if setting != nil && settingKind(c.setting) != setting.kind {
			return nil, fmt.Errorf("build_setting_default must be a %s", setting.kind)
		}
		if cfg != nil && cfg != noneTransition {
			c.incoming = &ruleTransition{attrs: starlark.StringDict{"name": starlark.String(r.name)}}
		}
		for i := range fields {
			f := &fields[i]
			if !analysisTest && f.cfg != nil && f.cfg != noneTransition && f.cfg.impl == nil {
				r.selectErr = fmt.Errorf("%s: analysis_test_transition outside an analysis test", f.name)
				continue
			}
			if f.unsupported != "" {
				r.selectErr = fmt.Errorf("%s: unsupported %s", f.name, f.unsupported)
				continue
			}
			if init == nil && f.kind == "bool" && values[i] != nil {
				v, err := boolAttribute(f.name, values[i])
				if err != nil {
					return nil, err
				}
				values[i] = v
			}
			val := cmp.Or(values[i], f.def)
			_, selected := val.(*selectExpr)
			if c.incoming != nil && !selected && f.compute == nil && val != nil {
				c.incoming.attrs[f.name] = val
			}
			// A select key can require an entire SDK repository. Wait for
			// this configured target to be visited, except for outputs needed
			// to index the package. Computed defaults follow their inputs.
			if (selected || f.compute != nil || f.name == "_allowlist_function_transition") && f.kind != "output" && f.kind != "output_list" {
				c.deferred = append(c.deferred, pendingAttr{f, values[i]})
				continue
			}
			if err := r.bindAttr(p, f, values[i]); err != nil {
				return p.deferRule(fn, kwargs, err)
			}
		}
		return p.addRule(r)
	})
	p.saveSchema(ruleFn, attrs)
	return ruleFn, nil
}

type ruleInitializer struct {
	starlark.Callable
	fields []ruleField
	attrs  *starlark.Dict
	index  map[string]int
}

// Bazel accepts integer 0 and 1 at attribute call sites, but not as
// attr.bool defaults. Convert every branch without selecting a configuration
// or changing a select shared with an integer attribute.
func boolValue(name string, v starlark.Value) (starlark.Value, error) {
	switch x := v.(type) {
	case starlark.Bool:
		return x, nil
	case starlark.Int:
		if n, ok := x.Int64(); ok && (n == 0 || n == 1) {
			return starlark.Bool(n == 1), nil
		}
	}
	return nil, fmt.Errorf("%s: expected one of [False, True, 0, 1], got %s (%s)", name, v, v.Type())
}

func boolAttribute(name string, v starlark.Value) (starlark.Value, error) {
	expr, ok := v.(*selectExpr)
	if !ok {
		return boolValue(name, v)
	}
	if expr.choices == nil {
		return nil, fmt.Errorf("%s: cannot concatenate boolean selects", name)
	}
	out := *expr
	out.choices = starlark.NewDict(expr.choices.Len())
	for key, value := range expr.choices.Entries() {
		if value != starlark.None {
			b, err := boolValue(name, value)
			if err != nil {
				return nil, fmt.Errorf("select branch %s: %w", key, err)
			}
			value = b
		}
		out.choices.SetKey(key, value)
	}
	return &out, nil
}

// Initializers see only explicitly supplied public attributes, before
// defaults or selects. New labels are relative to the rule definition;
// labels passed through from the BUILD file retain their original package.
func (init *ruleInitializer) apply(p *loader, thread *starlark.Thread, r *rule, values []starlark.Value) error {
	convert := func(from string, f *ruleField, v starlark.Value) (starlark.Value, error) {
		if _, selected := v.(*selectExpr); selected && f.kind != "bool" {
			return v, nil
		}
		switch f.kind {
		case "output", "output_list":
			return v, nil
		}
		attr, _, _ := init.attrs.Get(starlark.String(f.name))
		return p.a.typedAttribute(from, init.Name(), f.name, attr.(*starlarkstruct.Struct), v)
	}
	call := []starlark.Tuple{{starlark.String("name"), starlark.String(r.name)}}
	for i, value := range values {
		if value != nil && !strings.HasPrefix(init.fields[i].name, "_") {
			v, err := convert(p.pkg, &init.fields[i], value)
			if err != nil {
				return err
			}
			if init.fields[i].kind == "bool" {
				values[i] = v
			}
			call = append(call, starlark.Tuple{starlark.String(init.fields[i].name), v})
		}
	}
	result, err := starlark.Call(thread, init.Callable, nil, call)
	if err != nil || result == starlark.None {
		return err
	}
	updates, ok := result.(*starlark.Dict)
	if !ok {
		return fmt.Errorf("%s: rule initializer must return a dict or None", init.Name())
	}
	for _, pair := range updates.Items() {
		if pair[0] == starlark.String("name") && pair[1] == starlark.String(r.name) {
			continue
		}
		name, _ := starlark.AsString(pair[0])
		i, ok := init.index[name]
		if !ok {
			return fmt.Errorf("%s: initializer cannot set %s", init.Name(), pair[0])
		}
		if pair[1] == starlark.None {
			values[i] = nil
			continue
		}
		values[i], err = convert(r.custom.defPkg, &init.fields[i], pair[1])
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *rule) bindAttr(p *loader, f *ruleField, supplied starlark.Value) error {
	c, name := r.custom, f.name
	val := cmp.Or(supplied, f.def)
	if name == "_allowlist_function_transition" {
		l := val.(labelValue)
		pkg, err := p.a.load(l.pkg)
		if err != nil {
			return err
		}
		group := pkg.rules[l.name]
		if group == nil || group.kind != "package_group" || !group.matchesPackage(l.pkg, c.defPkg) && !group.matchesPackage(l.pkg, p.pkg) {
			return fmt.Errorf("function transition not permitted by %s", l)
		}
		return nil
	}
	if fn := f.compute; fn != nil {
		args := make(starlark.Tuple, fn.NumParams())
		for j := range args {
			param, _ := fn.Param(j)
			if param == "name" {
				args[j] = starlark.String(r.name)
			} else {
				args[j] = c.values[param]
			}
			if args[j] == nil {
				return fmt.Errorf("%s: unavailable attribute %s", name, param)
			}
		}
		var err error
		val, err = starlark.Call(p.thread(fn.Name(), c.defPkg), fn, args, nil)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if expr, ok := val.(*selectExpr); ok {
		var err error
		val, err = expr.resolve(p)
		if err != nil {
			return err
		}
		// A selected None has the same effect as omitting the attribute.
		// tar.bzl uses this to fall back to uncompressed archives.
		if val == starlark.None && supplied != nil {
			return r.bindAttr(p, f, nil)
		}
	}
	if val == nil {
		return fmt.Errorf("missing attribute %s", name)
	}
	if f.nonempty && !bool(val.Truth()) {
		return fmt.Errorf("%s cannot be empty", name)
	}
	// Bazel checks values= on supplied arguments. An omitted
	// attr.string can still default to "" outside that list.
	if f.allowed != nil && supplied != nil {
		if err := checkAllowed(name, val, f.allowed); err != nil {
			return err
		}
	}
	switch f.kind {
	case "string_list", "int_list", "output_list":
		val = listAttribute(val)
	}
	c.values[name] = val
	switch f.kind {
	case "label", "files", "executable", "label_list", "label_keyed_string_dict", "string_keyed_label_dict":
		in := inputAttr{kind: f.kind, exec: f.exec, required: f.required, cfg: f.cfg, extensions: f.extensions, aspects: f.aspects}
		in.single = f.kind == "label" || f.single
		in.allowRules = f.allowRules
		in.sortLabels, in.skipOutputs = f.sortLabels, f.skipOutputs
		var items starlark.Iterable = starlark.Tuple{val}
		if f.kind == "label_list" {
			// Bazel coerces dictionary keys in insertion order. For
			// example bazel_env forwards its toolchain name map.
			switch list := val.(type) {
			case *starlark.List:
				items = list
			case starlark.Tuple:
				items = list
			case *starlark.Dict:
				items = list
			default:
				return fmt.Errorf("%s requires a list of labels", name)
			}
		} else if f.kind == "label_keyed_string_dict" || f.kind == "string_keyed_label_dict" {
			dict, ok := val.(*starlark.Dict)
			if !ok {
				return fmt.Errorf("%s requires a dictionary", name)
			}
			labels := make(starlark.Tuple, 0, dict.Len())
			for _, pair := range dict.Items() {
				item, alias := pair[0], pair[1]
				if f.kind == "string_keyed_label_dict" {
					item, alias = alias, item
				}
				if _, ok := starlark.AsString(alias); !ok {
					return fmt.Errorf("%s requires %s", name, f.kind)
				}
				labels = append(labels, item)
				in.aliases = append(in.aliases, alias)
			}
			items = labels
		}
		for item := range starlark.Elements(items) {
			switch item.(type) {
			case labelValue, starlark.String:
				// A string may reference an optional external repository.
				// Resolve it only if this target is actually requested.
				in.labels = append(in.labels, item)
			case starlark.NoneType:
				if f.kind == "label_list" || in.aliases != nil {
					return fmt.Errorf("%s requires labels", name)
				}
			default:
				return fmt.Errorf("%s requires a label, got %s", name, item.Type())
			}
		}
		c.inputs[name] = in
		return nil
	}
	if val == starlark.None {
		return nil
	}
	switch f.kind {
	case "string_list":
		var list stringList
		if err := list.Unpack(val); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	case "int":
		var n int32
		if err := starlark.AsInt(val, &n); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if r.kind == "custom_test" && name == "shard_count" && supplied != nil {
			r.shardCount = n
		}
	case "int_list":
		list, ok := val.(*starlark.List)
		if !ok {
			return fmt.Errorf("%s requires a list of integers", name)
		}
		for item := range list.Elements() {
			var n int32
			if err := starlark.AsInt(item, &n); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	case "string_dict", "string_list_dict":
		dict, err := stringDictAttr(name, f.kind, val)
		if err != nil {
			return err
		}
		c.values[name] = dict
	case "string":
		_, ok := starlark.AsString(val)
		if !ok {
			return fmt.Errorf("%s must be a string", name)
		}
	case "output", "output_list":
		var names stringList
		if f.kind == "output" {
			text, ok := starlark.AsString(val)
			if !ok {
				return fmt.Errorf("%s must be an output label", name)
			}
			names = stringList{text}
		} else if err := names.Unpack(val); err != nil {
			return err
		}
		if c.outputs == nil {
			c.outputs = make(map[string][]string)
		}
		c.outputs[name] = make([]string, 0, len(names))
		for _, text := range names {
			out, err := p.a.parseLabel(p.pkg, text)
			if err != nil || out.pkg != p.pkg {
				return fmt.Errorf("invalid output label %q", text)
			}
			c.outputs[name] = append(c.outputs[name], out.name)
			r.outs = append(r.outs, out.name)
		}
	}
	return nil
}

type textAction struct {
	executable    bool              // requested mode distinguishes producers during analysis
	Content       string            `json:",omitempty"`
	Packed        *packedText       `json:",omitempty"`
	Substitutions [][2]string       `json:",omitempty"`
	Transform     deferredFunction  `json:",omitempty"`
	Args          *argChunk         `json:",omitempty"`
	Manifest      map[string]string `json:",omitempty"` // logical path -> exec path, resolved on this worker
}

// Rule transitions see selects in the incoming configuration. Keep the
// original expressions for the implementation in the resulting configuration.
func (a *analyzer) incomingAttrs(pkg string, c *customRule) error {
	attrs := c.incoming.attrs
	f := a.files[pkg]
	p := loader{a: a, pkg: pkg, conditions: f.conditions, rules: f.rules, configured: true}
	for _, attr := range c.deferred {
		field := attr.field
		expr, ok := attr.value.(*selectExpr)
		if !ok || attrs[field.name] != nil {
			continue
		}
		if p.transitionOutputs == nil {
			p.transitionOutputs = make(map[string]bool, len(c.cfg.outputs))
			for _, output := range c.cfg.outputs {
				key, err := a.transitionKey(c.cfg, output)
				if err != nil {
					return err
				}
				p.transitionOutputs[key] = true
			}
		}
		val, err := expr.resolve(&p)
		// A transition cannot read a select on one of its own outputs.
		// The rule still resolves it in the resulting configuration.
		if errors.Is(err, errTransitionSelect) || errors.Is(err, errNoMatch) {
			continue
		}
		if err != nil {
			return err
		}
		if val == starlark.None && field.def != nil {
			val = field.def
		}
		val, err = a.transitionAttr(pkg, c, field.name, field.kind, val)
		if err != nil {
			return err
		}
		attrs[field.name] = val
	}
	return a.transitionLabels(pkg, c, attrs)
}

// Transitions see Labels before dependency resolution. The caller's BUILD
// package matters even when the transition comes from an external .bzl.
func (a *analyzer) transitionAttr(pkg string, c *customRule, key, kind string, v starlark.Value) (starlark.Value, error) {
	switch kind {
	case "label", "files", "executable", "label_list", "label_keyed_string_dict", "string_keyed_label_dict":
		if kind == "label_list" {
			switch items := v.(type) {
			case *starlark.Dict:
				v = starlark.NewList(items.Keys())
			case starlark.Tuple:
				v = starlark.NewList(items)
			}
		}
		from := pkg
		if strings.HasPrefix(key, "_") {
			from = c.defPkg
		}
		return a.coerceAttribute(from, c.class, key, starlark.String(kind), v, "")
	}
	return v, nil
}

func (a *analyzer) transitionLabels(pkg string, c *customRule, attrs starlark.StringDict) error {
	for key, in := range c.inputs {
		if attrs[key] == nil {
			continue
		}
		v, err := a.transitionAttr(pkg, c, key, in.kind, attrs[key])
		if err != nil {
			return err
		}
		attrs[key] = v
	}
	return nil
}

// Resolution visits one configuration at a time. Bazel flattens the
// results in label order, with each configured target appearing once.
// In particular a source file belongs to every split but has no config.
func (in *inputAttr) configuredDict(branches []branch, deps []starlark.Value, split *starlark.Dict) (*starlark.Dict, []starlark.Value, error) {
	n := len(in.labels)
	stringsFirst := in.kind == "string_keyed_label_dict"
	dict := starlark.NewDict(n)
	if n == 0 {
		return dict, deps, nil
	}
	type configured struct {
		label
		cfg *analyzer
	}
	seen := make(map[configured]*dependency, len(deps))
	flat := make([]starlark.Value, 0, len(deps))
	for i, alias := range in.aliases {
		for j := range branches {
			index := j*n + i
			d := deps[index].(*dependency)
			k := configured{d.label, d.aspectConfig()}
			if prev := seen[k]; prev != nil {
				if !stringsFirst && j == 0 {
					return nil, nil, fmt.Errorf("duplicate label %s", d)
				}
				deps[index] = prev // split keys must work as lookups in ctx.attr
				continue
			}
			seen[k] = d
			flat = append(flat, d)
			if !stringsFirst {
				if err := dict.SetKey(d, alias); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	// Split keys follow the first prerequisite. For an unconfigured
	// source, all keys arrive together in the transition's original order.
	var order []int
	if len(branches) > 1 && deps[0].(*dependency).aspectConfig() == nil {
		order = make([]int, len(branches))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(i, j int) int { return cmp.Compare(branches[i].order, branches[j].order) })
	}
	for j := range branches {
		if order != nil {
			j = order[j]
		}
		row := deps[j*n : (j+1)*n]
		var value starlark.Value
		if stringsFirst {
			// The last configured target for each string wins in ctx.attr.
			m := dict
			if j != len(branches)-1 {
				m = starlark.NewDict(n)
			}
			for i, d := range row {
				if err := m.SetKey(in.aliases[i], d); err != nil {
					return nil, nil, err
				}
			}
			value = m
		} else if split != nil {
			value = starlark.NewList(row)
		}
		if split != nil {
			if err := split.SetKey(branches[j].key, value); err != nil {
				return nil, nil, err
			}
		}
	}
	return dict, flat, nil
}

// Rules and aspects resolve their own attribute edges in the same way.
// Return the data labels used for location expansion in executable args.
func (a *analyzer) configureContext(thread *starlark.Thread, l label, r *rule, ctx *ruleContext) ([]label, error) {
	c := r.custom
	if len(c.deferred) != 0 {
		pkg := a.files[l.pkg]
		p := loader{a: a, pkg: l.pkg, conditions: pkg.conditions, rules: pkg.rules, configured: true}
		for _, attr := range c.deferred {
			if err := r.bindAttr(&p, attr.field, attr.value); err != nil {
				return nil, err
			}
		}
		// When first visited as a transition destination, keep the selects
		// for a later direct visit, including their condition dependencies.
		if tr := c.incoming; tr == nil || tr.result != nil {
			c.deferred = nil
		}
	}
	inputs, outputs := starlark.StringDict{}, starlark.StringDict{}
	filesByAttr, executables := fileAttributes{}, starlark.StringDict{}
	actions := ctx.actions
	if len(r.templateDeps) != 0 {
		var err error
		actions.templateVars, err = a.templateVariables(l.pkg, r.templateDeps, nil)
		if err != nil {
			return nil, err
		}
	}
	var split, raw starlark.StringDict
	var dataLabels []label
	if ctx.rule == nil {
		c.values["name"] = starlark.String(l.name)
	}
	for _, in := range c.inputs {
		if in.cfg != nil && in.cfg != noneTransition {
			raw = maps.Clone(c.values)
			if err := a.transitionLabels(l.pkg, c, raw); err != nil {
				return nil, err
			}
			split = starlark.StringDict{}
			break
		}
	}
	for _, key := range c.values.Keys() {
		if in, ok := c.inputs[key]; ok {
			cfg := a
			if in.exec && len(in.labels) != 0 {
				var err error
				cfg, err = a.execution()
				if err != nil {
					return nil, err
				}
			}
			deps := make([]starlark.Value, 0, len(in.labels))
			filesByAttr[key] = make([]*fileSet, 0, len(in.labels))
			if in.single {
				inputs[key] = starlark.None
			}
			if in.kind == "executable" {
				executables[key] = starlark.None
			}
			branches := []branch{{key: starlark.None, cfg: cfg}}
			isDict := in.kind == "label_keyed_string_dict" || in.kind == "string_keyed_label_dict"
			var byKey *starlark.Dict
			if in.cfg == noneTransition {
				branches[0].cfg = a.noConfig()
			} else if in.cfg != nil {
				var err error
				branches, err = a.transition(in.cfg, raw, false)
				if err != nil {
					return nil, err
				}
				byKey = starlark.NewDict(len(branches))
				split[key] = byKey
			}
			for _, branch := range branches {
				cfg := branch.cfg
				start := len(deps)
				for _, item := range in.labels {
					from := l.pkg
					if strings.HasPrefix(key, "_") {
						// Implicit dependencies are visible from the defining
						// .bzl package, including its private tools and templates.
						from = c.defPkg
					}
					var dep label
					if v, ok := item.(labelValue); ok {
						dep = v.label
					} else {
						var err error
						dep, err = a.parseLabel(from, string(item.(starlark.String)))
						if err != nil {
							return nil, err
						}
					}
					child, err := cfg.resolve(dep, from)
					if err != nil {
						return nil, err
					}
					d := cfg.dependency(dep, child)
					// Bazel accepts a matching rule class OR a complete set
					// of required providers, including custom implementations.
					if !slices.Contains(in.allowRules, child.class) {
						if in.required != nil && in.required.Len() != 0 {
							match, err := (target{providers: d.providers}).satisfies(in.required, nil)
							if err != nil {
								return nil, err
							}
							if !match {
								return nil, fmt.Errorf("%s: %s lacks required providers %s", key, dep, in.required)
							}
						} else if len(in.allowRules) != 0 {
							return nil, fmt.Errorf("%s: %s must be one of %v", key, dep, in.allowRules)
						}
					}
					set := d.files
					if !in.acceptsFiles(d) {
						return nil, fmt.Errorf("%s: %s requires a file matching %v", key, dep, in.extensions)
					}
					if in.aspects != nil {
						if err := d.applyAspects(in.aspects); err != nil {
							return nil, fmt.Errorf("%s: %s: %w", key, dep, err)
						}
						if owner := d.aspectConfig(); ctx.rule == nil && owner != nil {
							owner.materializeValidations(d.providers)
						}
					}
					deps = append(deps, d)
					if in.single {
						files := set.flatten()
						if len(files) != 1 {
							return nil, fmt.Errorf("%s requires a single input", key)
						}
						inputs[key] = files[0]
					}
					if in.kind == "executable" {
						f := d.fileTool
						if f == nil && len(child.programs) == 1 {
							f = d.runtime.file(child.programs[0])
						}
						if f == nil {
							return nil, fmt.Errorf("%s requires an executable: %s", key, dep)
						}
						executables[key] = f
						if actions.toolFiles == nil {
							actions.toolFiles = make(map[*ruleFile]runfileManifest)
						}
						actions.toolFiles[f] = child.manifest()
					}
				}
				if in.sortLabels && len(deps)-start > 1 {
					slices.SortFunc(deps[start:], func(x, y starlark.Value) int {
						return compareLabels(x.(*dependency).label, y.(*dependency).label)
					})
				}
				if byKey != nil && len(deps) > start && !isDict {
					v := deps[start]
					if in.kind == "label_list" {
						v = starlark.NewList(deps[start:])
					}
					if err := byKey.SetKey(branch.key, v); err != nil {
						return nil, err
					}
				}
			}
			if isDict {
				var err error
				c.values[key], deps, err = in.configuredDict(branches, deps, byKey)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
			} else if in.kind == "label_list" || byKey != nil {
				c.values[key] = starlark.NewList(deps)
			} else if len(deps) == 1 {
				c.values[key] = deps[0]
			}
			for _, value := range deps {
				d := value.(*dependency)
				filesByAttr[key] = append(filesByAttr[key], d.files)
				if key == "data" && len(r.args) > 0 {
					dataLabels = append(dataLabels, d.label)
				}
			}
		}
		if c.values[key] == starlark.None {
			outputs[key] = starlark.None
		}
	}
	for key, names := range c.outputs {
		var files []starlark.Value
		for _, out := range names {
			f, err := actions.declare(out, "declare_file")
			if err != nil {
				return nil, err
			}
			files = append(files, f)
		}
		if _, list := c.values[key].(*starlark.List); list {
			outputs[key] = starlark.NewList(files)
		} else {
			outputs[key] = files[0]
		}
	}
	c.values.Freeze()
	toolchains, err := a.resolveToolchains(thread, c.defPkg, c.toolchains, actions)
	if err != nil {
		return nil, err
	}
	ctx.files, ctx.toolchains = filesByAttr, toolchains
	if err := a.resolveExecGroups(thread, c.defPkg, c.groups, actions); err != nil {
		return nil, err
	}
	ctx.attr, ctx.file, ctx.executable = record("attr", c.values), record("file", inputs), record("executable", executables)
	if ctx.rule == nil {
		filesByAttr[a.metadataAttr()] = nil
		ctx.metadata = r.metadata
		outputs.Freeze()
		ctx.outputs = &ruleOutputs{Struct: record("outputs", outputs), names: r.outs}
		if r.executable {
			ctx.outputs.actions = actions
		}
	}
	if split != nil {
		split.Freeze()
		ctx.split = record("split_attr", split)
	}
	if c.setting != nil {
		ctx.setting = a.settings[l.settingKey()]
		if ctx.setting == nil {
			ctx.setting = c.setting
		}
	}
	return dataLabels, nil
}

func (a *analyzer) resolveCustom(l label, r *rule) (target, error) {
	c := r.custom
	if err := a.requireHost(c.defPkg, c.defExec); err != nil {
		return target{}, err
	}
	if err := a.requireHost(l.pkg, r.execConstraints); err != nil {
		return target{}, err
	}
	ctx := &ruleContext{
		fragments: c.fragments, features: a.featureRequests(l.pkg, c.features),
		actions: &ruleActions{analyzer: a, owner: l},
	}
	if c.testable {
		ctx.actions.inspection = &actionInspection{files: make(map[string]*ruleFile)}
	}
	thread := a.thread(l.String())
	dataLabels, err := a.configureContext(thread, l, r, ctx)
	if err != nil {
		return target{}, err
	}
	var t target
	for _, name := range r.outs {
		t.files = append(t.files, a.binPrefix()+path.Join(l.pkg, name))
	}
	if err := c.subrules.configure(thread, ctx); err != nil {
		return target{}, err
	}
	result, err := starlark.Call(thread, c.impl, starlark.Tuple{ctx}, nil)
	if err != nil {
		if a.settings[allowFailuresOption] == starlark.True {
			return failedAnalysis(l, err)
		}
		return target{}, err
	}
	if err := t.acceptProviders(result, false); err != nil {
		return target{}, err
	}
	if c.analysisTest {
		if err := ctx.analysisTestScript(t.providers["AnalysisTestResultInfo"]); err != nil {
			return target{}, err
		}
	}
	if err := ctx.actions.finish(); err != nil {
		return target{}, err
	}
	if c.testable {
		if err := t.acceptProviders(ctx.actions.inspection.snapshot(), false); err != nil {
			return target{}, err
		}
	}
	a.materializeValidations(t.providers)
	if c.provides != nil {
		for item := range c.provides.Elements() {
			if item == defaultInfoBuiltin {
				continue
			}
			p, ok := item.(*provider)
			if !ok || t.providers[p.key] == nil {
				return target{}, fmt.Errorf("rule did not return advertised provider %s", item)
			}
		}
	}
	if err := ctx.checkExecutable(&t); err != nil {
		return target{}, err
	}
	if len(t.programs) != 0 && t.defaultSet != nil {
		t.runfiles, t.shadowed = runfilePaths(t.defaultSet.files.appendNames(nil), a.binPrefix())
		t.links = t.defaultSet.links
	}
	if len(r.args) > 0 {
		locations := make(map[label][]string)
		for i, dep := range dataLabels {
			locations[dep] = ctx.files["data"][i].appendNames(nil)
		}
		if err := a.programArgs(l.pkg, t.programs[0], r.args, locations); err != nil {
			return target{}, err
		}
	}
	// Later aspects need the selected, transitioned edges, not the original
	// labels. Share the frozen attributes and lazy file sets with them.
	*c = customRule{class: c.class, cfg: c.cfg, incoming: c.incoming, setting: c.setting, provides: c.provides, values: c.values, configuredFiles: ctx.configuredFiles, registered: ctx.actions.registered}
	return t, nil
}

// Action sharing requires the same mnemonic, inputs, complete output list
// and execution details. Materializing the first producer doesn't change it.
func (prev *action) shareableWith(next *action) bool {
	other := *prev
	other.emitted = next.emitted
	return reflect.DeepEqual(&other, next)
}

// Rule and aspect outputs are both deferred until a consumer requests them.
func (s *ruleActions) finish() error {
	a := s.analyzer
	for name, declared := range s.outputs {
		producer := declared.producer
		if producer == nil {
			return fmt.Errorf("no action produces %s", name)
		}
		if a.producers == nil {
			a.producers = make(map[string]*action)
		}
		if prev := a.producers[name]; prev != nil {
			if !prev.shareableWith(producer) {
				return fmt.Errorf("conflicting output %s", name)
			}
			continue
		}
		a.producers[name] = producer
		if declared.file.directory {
			if a.treeFiles == nil {
				a.treeFiles = make(map[string]*ruleFile)
			}
			a.treeFiles[name] = declared.file
		}
	}
	return nil
}

func (s *ruleActions) text(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var output, template *ruleFile
	var substitutions *starlark.Dict
	var computed *templateDict
	act := action{Text: new(textAction)}
	var content starlark.Value
	params := []any{}
	if fn.Name() == "write" {
		params = append(params, "output", &output, "content", &content, "is_executable?", &act.Text.executable)
	} else {
		params = append(params, "template", &template, "output", &output, "substitutions", &substitutions)
		params = append(params, "is_executable?", &act.Text.executable, "computed_substitutions??", &computed)
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	if obj, ok := content.(*commandArgs); ok {
		chunk := obj.snapshot()
		if len(chunk.Expansions) == 0 {
			act.Text.Content = paramContent(chunk.Values, chunk.Format)
		} else {
			// write always writes the full contents, ignoring use_param_file.
			chunk.Param = nil
			act.Text.Args = &chunk
			for _, group := range chunk.Expansions {
				for _, i := range group.Trees {
					act.Inputs = append(act.Inputs, group.Values[i])
				}
			}
			act.Inputs = unique(act.Inputs)
		}
	} else if content != nil {
		text, ok := starlark.AsString(content)
		if !ok {
			return nil, fmt.Errorf("write content must be a string or Args")
		}
		act.Text.Content = text
	} else if template != nil {
		if !s.available(template) {
			return nil, fmt.Errorf("undeclared template")
		}
		act.Inputs = []string{template.name}
		for _, pair := range substitutions.Items() {
			k, keyOK := starlark.AsString(pair[0])
			v, valOK := starlark.AsString(pair[1])
			if !keyOK || !valOK {
				return nil, fmt.Errorf("expected string substitutions")
			}
			act.Text.Substitutions = append(act.Text.Substitutions, [2]string{k, v})
		}
		if computed != nil {
			act.Text.Substitutions = append(act.Text.Substitutions, computed.entries...)
		}
	}
	return starlark.None, s.register(&act, starlark.Tuple{output}, "")
}

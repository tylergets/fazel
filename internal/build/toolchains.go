package build

import (
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var templateVariableInfo = &provider{key: "TemplateVariableInfo"}
var toolchainInfo = &provider{key: "ToolchainInfo"}
var featureFlagInfo = &provider{key: "FeatureFlagInfo", fields: map[string]bool{"value": true}}
var testToolchainType = label{"external/bazel_tools/tools/test", "default_test_toolchain_type"}

// rules_cc constructs an empty compilation context at module load, even
// when the consumer only imports a non-C++ toolchain.
var ccCommon = record("cc_common", starlark.StringDict{
	"CcToolchainInfo": ccToolchainInfo,
	"is_cc_toolchain_resolution_enabled_do_not_use": starlark.NewBuiltin("is_cc_toolchain_resolution_enabled_do_not_use", ccResolutionEnabled),
	"configure_features":                            starlark.NewBuiltin("configure_features", configureFeatures),
	"is_enabled":                                    starlark.NewBuiltin("is_enabled", ccEnabled),
	"get_tool_for_action":                           starlark.NewBuiltin("get_tool_for_action", ccAction),
	"action_is_enabled":                             starlark.NewBuiltin("action_is_enabled", ccAction),
	"get_execution_requirements":                    starlark.NewBuiltin("get_execution_requirements", ccAction),
	"create_compile_variables":                      starlark.NewBuiltin("create_compile_variables", ccVariables),
	"create_link_variables":                         starlark.NewBuiltin("create_link_variables", ccVariables),
	"get_memory_inefficient_command_line":           starlark.NewBuiltin("get_memory_inefficient_command_line", ccAction),
	"get_environment_variables":                     starlark.NewBuiltin("get_environment_variables", ccAction),
	"create_library_to_link":                        starlark.NewBuiltin("create_library_to_link", createLibraryToLink),
	"create_linker_input":                           starlark.NewBuiltin("create_linker_input", createLinkerInput),
	"create_compilation_context":                    starlark.NewBuiltin("create_compilation_context", createCompilationContext),
	"create_linking_context":                        starlark.NewBuiltin("create_linking_context", createLinkingContext),
	"merge_cc_infos":                                starlark.NewBuiltin("merge_cc_infos", mergeCcInfos),
	"do_not_use_tools_cpp_compiler_present":         starlark.NewBuiltin("do_not_use_tools_cpp_compiler_present", unsupportedBuiltin),
	"internal_DO_NOT_USE": constantBuiltin("internal_DO_NOT_USE", record("cc_internal", starlark.StringDict{
		"check_private_api":                     starlark.NewBuiltin("check_private_api", ccCheckPrivateAPI),
		"actions2ctx_cheat":                     starlark.NewBuiltin("actions2ctx_cheat", ccActionContext),
		"wrap_link_actions":                     starlark.NewBuiltin("wrap_link_actions", ccActionContext),
		"maybe_hash_preserve_extension":         starlark.NewBuiltin("maybe_hash_preserve_extension", ccSolibName),
		"intern_seq":                            starlark.NewBuiltin("intern_seq", ccLinkSequence),
		"get_link_args":                         starlark.NewBuiltin("get_link_args", ccLinkArgs),
		"is_tree_artifact":                      starlark.NewBuiltin("is_tree_artifact", ccIsTree),
		"get_artifact_name_for_category":        starlark.NewBuiltin("get_artifact_name_for_category", ccArtifactName),
		"declare_compile_output_file":           starlark.NewBuiltin("declare_compile_output_file", ccDeclareObject),
		"create_cc_compile_action":              starlark.NewBuiltin("create_cc_compile_action", ccCompileAction),
		"per_file_copts":                        starlark.NewBuiltin("per_file_copts", ccPerFileOptions),
		"intern_string_sequence_variable_value": starlark.NewBuiltin("intern_string_sequence_variable_value", ccStringSequence),
		"cc_toolchain_variables":                starlark.NewBuiltin("cc_toolchain_variables", ccVariableSet),
		"combine_cc_toolchain_variables":        starlark.NewBuiltin("combine_cc_toolchain_variables", combineCCVariables),
		"create_header_info":                    starlark.NewBuiltin("create_header_info", createHeaderInfo),
		"create_header_info_with_deps":          starlark.NewBuiltin("create_header_info_with_deps", mergeHeaderInfo),
		"freeze": starlark.NewBuiltin("freeze", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var v starlark.Value
			if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &v); err != nil {
				return nil, err
			}
			v.Freeze()
			return v, nil
		}),
	})),
})

func constantBuiltin(name string, value starlark.Value) *starlark.Builtin {
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs); err != nil {
			return nil, err
		}
		return value, nil
	})
}

var platformCommon = record("platform_common", starlark.StringDict{
	"PlatformInfo":          platformInfo,
	"ConstraintSettingInfo": constraintSettingInfo,
	"ConstraintValueInfo":   constraintValueInfo,
	"TemplateVariableInfo":  templateVariableInfo,
	"ToolchainInfo":         toolchainInfo,
})

// A toolchain type resolves to a configured implementation. Keep its
// identity for aspects, but expose only ToolchainInfo through ctx.toolchains.
type resolvedToolchain struct {
	info        starlark.Value
	impl        label
	target      target
	unavailable error
}

// The toolchains attribute can name concrete provider targets or types.
func (a *analyzer) templateVariables(pkg string, deps stringList, tools *[]string) (map[string]string, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	vars := map[string]string{}
	for _, text := range deps {
		l, err := a.parseLabel(pkg, text)
		if err != nil {
			return nil, err
		}
		t, err := a.resolve(l, pkg)
		if err != nil {
			return nil, err
		}
		if t.class == "toolchain_type" {
			selected, err := a.requiredToolchain(l)
			if err != nil {
				return nil, err
			}
			t = selected.target
		}
		info := t.providers[templateVariableInfo.key]
		if info == nil {
			return nil, fmt.Errorf("%s does not provide TemplateVariableInfo", l)
		}
		addTemplateVariables(vars, info)
		// Genrules can invoke a tool solely via a Make variable such as
		// $(ZSTD_BIN). Its files belong to the action, not to $(SRCS).
		if tools != nil {
			if t.defaults != nil {
				*tools = t.defaults.appendNames(*tools)
			} else {
				*tools = append(*tools, t.files...)
			}
		}
	}
	return vars, nil
}

func addTemplateVariables(vars map[string]string, info starlark.Value) {
	dict, _ := info.(*starlarkstruct.Struct).Attr("variables")
	for _, pair := range dict.(*starlark.Dict).Items() {
		name, _ := starlark.AsString(pair[0])
		if _, set := vars[name]; !set { // Bazel uses the first matching provider.
			vars[name], _ = starlark.AsString(pair[1])
		}
	}
}

func (a *analyzer) requiredToolchain(l label) (*resolvedToolchain, error) {
	want, err := a.followAliases(l)
	if err != nil {
		return nil, err
	}
	r, err := a.resolver()
	if err != nil {
		return nil, err
	}
	return a.mandatoryToolchain(r, want)
}

func (a *analyzer) mandatoryToolchain(r *resolver, want label) (*resolvedToolchain, error) {
	selected, err := a.toolchain(r, want)
	if err == nil && selected == nil {
		return nil, a.missingToolchain(want)
	}
	if selected != nil && selected.unavailable != nil {
		return nil, selected.unavailable
	}
	return selected, err
}

func (a *analyzer) missingToolchain(want label) error {
	if f := a.files[want.pkg]; f != nil {
		if r := f.rules[want.name]; r != nil && r.kind == "toolchain_type" && r.message != "" {
			return fmt.Errorf("no compatible registered toolchain for %s: %s", want, r.message)
		}
	}
	return fmt.Errorf("no compatible registered toolchain for %s", want)
}

var configCommon = record("config_common", starlark.StringDict{
	"FeatureFlagInfo": featureFlagInfo,
	"toolchain_type": starlark.NewBuiltin("toolchain_type", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name starlark.Value
		mandatory := true
		if err := starlark.UnpackArgs("toolchain_type", args, kwargs, "name", &name, "mandatory?", &mandatory); err != nil {
			return nil, err
		}
		switch name.(type) {
		case labelValue, starlark.String:
			return record("toolchain_type", starlark.StringDict{"name": name, "mandatory": starlark.Bool(mandatory)}), nil
		default:
			return nil, fmt.Errorf("expected a toolchain label, got %s", name)
		}
	}),
})

// rule() and exec_group() take sequences of strings. Only the target
// attribute also accepts Label objects supplied by a macro.
type execConstraintList []string

func (constraints *execConstraintList) Unpack(v starlark.Value) error {
	switch v.(type) {
	case *starlark.List, starlark.Tuple:
	default:
		return fmt.Errorf("expected list or tuple, got %s", v.Type())
	}
	list := v.(starlark.Indexable)
	*constraints = make(execConstraintList, list.Len())
	for i := range *constraints {
		text, ok := starlark.AsString(list.Index(i))
		if !ok {
			return fmt.Errorf("at index %d of exec_compatible_with, got element of type %s, want string", i, list.Index(i).Type())
		}
		(*constraints)[i] = text
	}
	return nil
}

type execGroup struct {
	*starlarkstruct.Struct
	types       toolchainRequirements
	constraints execConstraintList
}

func defineExecGroup(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	group := new(execGroup)
	if err := starlark.UnpackArgs("exec_group", args, kwargs, "toolchains?", &group.types, "exec_compatible_with?", &group.constraints); err != nil {
		return nil, err
	}
	group.Struct = starlarkstruct.FromKeywords(starlark.String("exec_group"), kwargs)
	return group, nil
}

// Keep declaration order for TemplateVariableInfo precedence. Each group
// has its own toolchain requirements but shares the local execution platform.
type execGroups struct{ declared *starlark.Dict }

func (groups *execGroups) Unpack(v starlark.Value) error {
	dict, ok := v.(*starlark.Dict)
	if !ok {
		return fmt.Errorf("expected a dictionary of execution groups")
	}
	groups.declared = starlark.NewDict(dict.Len())
	for key, value := range dict.Entries() {
		name, ok := starlark.AsString(key)
		_, valid := value.(*execGroup)
		if !ok || name == "" || !valid {
			return fmt.Errorf("invalid execution group %s", key)
		}
		groups.declared.SetKey(key, value)
	}
	return nil
}

func hasExecGroup(groups *starlark.Dict, name string) bool {
	if groups == nil {
		return false
	}
	_, ok, _ := groups.Get(starlark.String(name))
	return ok
}

func (a *analyzer) resolveExecGroups(thread *starlark.Thread, pkg string, groups execGroups, actions *ruleActions) error {
	if groups.declared == nil {
		return nil
	}
	result := starlark.NewDict(groups.declared.Len())
	for name, v := range groups.declared.Entries() {
		group := v.(*execGroup)
		if err := a.requireHost(pkg, group.constraints); err != nil {
			return fmt.Errorf("execution group %s has %w", name, err)
		}
		tools, err := a.resolveToolchains(thread, pkg, group.types, actions)
		if err != nil {
			return fmt.Errorf("execution group %s: %w", name, err)
		}
		result.SetKey(name, record("exec_group", starlark.StringDict{"toolchains": tools}))
	}
	result.Freeze()
	actions.execGroups = result
	return nil
}

type toolchainRequirement struct {
	name      starlark.Value
	mandatory bool
}

type toolchainRequirements []toolchainRequirement

func (types *toolchainRequirements) Unpack(v starlark.Value) error {
	list, ok := v.(*starlark.List)
	if !ok {
		return fmt.Errorf("expected list of toolchains")
	}
	for item := range list.Elements() {
		mandatory := true
		if req, ok := item.(*starlarkstruct.Struct); ok && req.Constructor() == starlark.String("toolchain_type") {
			item, _ = req.Attr("name")
			m, _ := req.Attr("mandatory")
			mandatory = bool(m.Truth())
		}
		switch item.(type) {
		case starlark.String, labelValue:
			*types = append(*types, toolchainRequirement{item, mandatory})
		default:
			return fmt.Errorf("expected toolchain label or config_common.toolchain_type")
		}
	}
	return nil
}

var emptyDict = func() *starlark.Dict {
	empty := starlark.NewDict(0)
	empty.Freeze()
	return empty
}()

// Optional requirements may describe a completely unused implementation
// (for example, a native launcher when the rule selected a shell script).
// Defer loading its toolchain repositories until the rule indexes the map.
type toolchainContext struct {
	a      *analyzer
	thread *starlark.Thread
	pkg    string
	types  *starlark.Dict
}

func (*toolchainContext) String() string       { return "<toolchain_context>" }
func (*toolchainContext) Type() string         { return "toolchain_context" }
func (*toolchainContext) Freeze()              {}
func (*toolchainContext) Truth() starlark.Bool { return true }
func (*toolchainContext) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: toolchain_context")
}
func (c *toolchainContext) Get(key starlark.Value) (starlark.Value, bool, error) {
	// A helper such as rules_go's go_context indexes the map using its
	// own apparent names, which may differ from the rule's declarations.
	if text, isString := starlark.AsString(key); isString {
		pkg := c.pkg
		if c.thread.CallStackDepth() > 0 {
			if from, ok := c.a.modulePkgs[c.thread.CallFrame(0).Pos.Filename()]; ok {
				pkg = from
			}
		}
		l, err := c.a.parseLabelMode(pkg, text, true)
		if err != nil {
			return nil, false, err
		}
		key = labelValue{l}
	}
	v, ok, err := c.types.Get(key)
	if !ok || err != nil {
		return nil, ok, err
	}
	t, err := c.a.toolchain(c.a.repos, v.(labelValue).label)
	if t == nil {
		return starlark.None, true, err
	}
	return t.info, true, err
}

func (a *analyzer) resolveToolchains(thread *starlark.Thread, pkg string, types toolchainRequirements, actions *ruleActions) (starlark.Value, error) {
	if len(types) == 0 {
		return emptyDict, nil
	}
	result := starlark.NewDict(len(types))
	for _, req := range types {
		r, err := a.resolver()
		if err != nil {
			return nil, err
		}
		resolved, ok := req.name.(labelValue)
		want := resolved.label
		if !ok {
			want, err = a.parseLabel(pkg, string(req.name.(starlark.String)))
			if err != nil {
				return nil, err
			}
		}
		declared := want
		want, err = a.followAliases(want)
		if err != nil {
			return nil, err
		}
		if req.mandatory {
			value, err := a.mandatoryToolchain(r, want)
			if err != nil {
				return nil, err
			}
			// A selected toolchain contributes Make variables even without
			// an explicit toolchains attribute on the target.
			if info := value.target.providers[templateVariableInfo.key]; info != nil {
				if actions.templateVars == nil {
					actions.templateVars = map[string]string{}
				}
				addTemplateVariables(actions.templateVars, info)
			}
		}
		value := labelValue{want}
		if declared != want {
			if err := result.SetKey(labelValue{declared}, value); err != nil {
				return nil, err
			}
		}
		if err := result.SetKey(value, value); err != nil {
			return nil, err
		}
	}
	result.Freeze()
	return &toolchainContext{a, thread, pkg, result}, nil
}

// A compatibility alias can be declared by one module while another
// module indexes ctx.toolchains using the underlying type's Label.
func (a *analyzer) followAliases(l label) (label, error) {
	var seen []label
	for !strings.HasPrefix(l.pkg, "external/bazel_tools/") {
		if strings.HasPrefix(constraintLabel(l).pkg, "external/platforms/") {
			break
		}
		f, err := a.load(l.pkg)
		if err != nil {
			return label{}, err
		}
		r := f.rules[l.name]
		if r == nil || r.kind != "alias" {
			break
		}
		if slices.Contains(seen, l) {
			return label{}, fmt.Errorf("alias cycle at %s", l)
		}
		seen = append(seen, l)
		if err := a.resolvePending(l.pkg, r); err != nil {
			return label{}, err
		}
		l, err = a.parseLabel(l.pkg, r.actual)
		if err != nil {
			return label{}, err
		}
	}
	return l, nil
}

// Registration order breaks ties among toolchains compatible with the
// local execution platform and the configured target platform.
func (a *analyzer) toolchain(r *resolver, want label) (*resolvedToolchain, error) {
	// An absent optional toolchain is also a result for this configuration.
	// Avoid rescanning every module's registrations for each consumer.
	if selected, ok := a.selected[want]; ok {
		if selected != nil && selected.info != starlark.None && selected.impl.name != "" {
			a.mappingScope.add(selected.impl, selected.target.mappingDeps)
		}
		return selected, nil
	}
	selected, err := a.findToolchain(r, want)
	if err == nil {
		if a.selected == nil {
			a.selected = make(map[label]*resolvedToolchain)
		}
		a.selected[want] = selected
	}
	return selected, err
}

func (a *analyzer) findToolchain(r *resolver, want label) (*resolvedToolchain, error) {
	for i, m := range r.modules {
		parent := ""
		if i != 0 && len(m.toolchains) != 0 {
			parent = "external/" + r.moduleRepo(m.name)
		}
		for _, text := range m.toolchains {
			if parent != "" && !strings.HasPrefix(text, "@") {
				if _, err := r.materialize(r.moduleRepo(m.name), m.name); err != nil {
					return nil, err
				}
			}
			selected, err := a.registeredToolchain(parent, text, want)
			if err != nil {
				return nil, fmt.Errorf("register_toolchains(%q) in %s: %w", text, m.name, err)
			}
			if selected != nil {
				return selected, nil
			}
		}
		// The Nix shell stands in for Bazel's built-in local_config_sh.
		// An explicit workspace registration takes precedence.
		if i == 0 && want == (label{"external/bazel_tools/tools/sh", "toolchain_type"}) {
			info := starlarkstruct.FromStringDict(toolchainInfo, starlark.StringDict{"path": starlark.String(os.Getenv("FAZEL_SCRIPT_SHELL"))})
			return &resolvedToolchain{info: info}, nil
		}
		if i == 0 && want == cppToolchainType {
			return a.localGCC()
		}
		// Bazel 9's built-in test toolchain constrains execution to the
		// target platform and supplies an empty ToolchainInfo.
		if i == 0 && r.separator == "+" && want == testToolchainType {
			return &resolvedToolchain{info: starlarkstruct.FromStringDict(toolchainInfo, nil)}, nil
		}
		// Bazel 9 registers its platform-specific launchers before any
		// dependency modules. On Linux these select the empty.sh tool.
		if i == 0 && r.separator == "+" && want.pkg == "external/bazel_tools/tools/launcher" {
			return a.registeredToolchain("external/bazel_tools", "//tools/launcher:all", want)
		}
	}
	return nil, nil
}

func (a *analyzer) registeredToolchain(parent, text string, want label) (*resolvedToolchain, error) {
	if strings.HasSuffix(text, "/...") {
		base := strings.TrimSuffix(text, "...")
		if !strings.HasSuffix(base, "//") {
			base = strings.TrimSuffix(base, "/")
		}
		l, err := a.parseLabel(parent, base+":all")
		if err != nil {
			return nil, err
		}
		packages, err := a.toolchainPackages(l.pkg)
		if err != nil {
			return nil, err
		}
		for _, pkg := range packages {
			selected, err := a.registeredPackage(label{pkg, "all"}, text, want, true)
			if err != nil || selected != nil {
				return selected, err
			}
		}
		return nil, nil
	}
	l, err := a.parseLabel(parent, text)
	if err != nil {
		return nil, err
	}
	return a.registeredPackage(l, text, want, false)
}

// Generated toolchain hubs often have no root BUILD. Inspect the recipe
// directly so registration alone never stages the SDKs they describe.
func (a *analyzer) toolchainPackages(pkg string) ([]string, error) {
	repo, rel := splitRepository(pkg)
	if r := a.graph.Repositories[repo]; r != nil && r.Generated != nil {
		// Every distinct toolchain type visits this pattern. The generated
		// BUILD paths are fixed once the repository rule has finished.
		if packages, ok := a.generatedHubs[pkg]; ok {
			return packages, nil
		}
		if err := a.loadRepoDefaults(pkg); err != nil {
			return nil, err
		}
		var packages []string
		for file := range r.Generated {
			if path.Base(file) != "BUILD" && path.Base(file) != "BUILD.bazel" {
				continue
			}
			dir := path.Dir(file)
			if rel == "" || dir == rel || strings.HasPrefix(dir, rel+"/") {
				child := path.Join("external", repo, dir)
				if !a.ignoredPackage(child) {
					packages = append(packages, child)
				}
			}
		}
		slices.Sort(packages)
		packages = slices.Compact(packages)
		if a.generatedHubs == nil {
			a.generatedHubs = make(map[string][]string)
		}
		a.generatedHubs[pkg] = packages
		return packages, nil
	}
	base := path.Clean(pkg)
	if packages, ok := a.graph.ToolchainPackages[base]; ok {
		return packages, nil
	}
	packages, err := a.base.discover(base)
	if err != nil {
		return nil, err
	}
	if a.graph.ToolchainPackages == nil {
		a.graph.ToolchainPackages = make(map[string][]string)
	}
	a.graph.ToolchainPackages[base] = packages
	return packages, nil
}

// Wildcard registrations can declare hundreds of types in one package.
// Index the prefix already visited in this configuration. Stop at the first
// match: later entries may refer to repositories we never need to load.
type registrationIndex struct {
	pending []string
	byType  map[label][]*rule
}

func (a *analyzer) registrationType(pkg string, r *rule) (label, error) {
	if err := a.resolvePending(pkg, r); err != nil {
		return label{}, err
	}
	typ, err := a.parseLabel(pkg, r.toolchainType)
	if err != nil {
		return label{}, err
	}
	if len(r.targetConstraints) != 0 {
		// rules_go registers CPU aliases. Resolve them against the target
		// platform just as for an ordinary rule, including setting defaults.
		p := loader{a: a, pkg: pkg, configured: true}
		if match, err := p.matchConstraints(r.targetConstraints); err != nil || !match {
			return label{}, err
		}
	}
	if match, err := a.execCompatible(pkg, r.execConstraints); err != nil || !match {
		return label{}, err
	}
	return a.followAliases(typ)
}

// Execution stays on the local host even when a transition selects a
// different target CPU. Check defaults on the host, not the target.
func (a *analyzer) execCompatible(pkg string, constraints []string) (bool, error) {
	host := loader{a: a.base, pkg: pkg, configured: true}
	return host.matchConstraints(constraints)
}

func (a *analyzer) requireHost(pkg string, constraints []string) error {
	if len(constraints) == 0 {
		return nil
	}
	match, err := a.execCompatible(pkg, constraints)
	if err != nil {
		return err
	}
	if !match {
		return fmt.Errorf("incompatible rule constraints")
	}
	return nil
}

func (a *analyzer) registeredPackage(l label, text string, want label, recursive bool) (*resolvedToolchain, error) {
	f, err := a.load(l.pkg)
	if err != nil {
		return nil, err
	}
	if !recursive && (l.name != "all" || f.rules[l.name] != nil) {
		r := f.rules[l.name]
		if r == nil || r.kind != "toolchain" {
			return nil, fmt.Errorf("%s is not a registered toolchain target", text)
		}
		typ, err := a.registrationType(l.pkg, r)
		if err != nil || typ != want {
			return nil, err
		}
		return a.selectRegistration(l.pkg, f, r, want)
	}
	index := f.toolchains
	if index == nil {
		index = &registrationIndex{byType: make(map[label][]*rule)}
		for name, r := range f.rules {
			if r.kind == "toolchain" && name == r.name {
				index.pending = append(index.pending, name)
			}
		}
		slices.Sort(index.pending)
		f.toolchains = index
	}
	for i := 0; ; i++ {
		for i >= len(index.byType[want]) {
			if len(index.pending) == 0 {
				return nil, nil
			}
			r := f.rules[index.pending[0]]
			typ, err := a.registrationType(l.pkg, r)
			if err != nil {
				return nil, err
			}
			index.pending = index.pending[1:]
			if typ != (label{}) {
				index.byType[typ] = append(index.byType[typ], r)
			}
		}
		selected, err := a.selectRegistration(l.pkg, f, index.byType[want][i], want)
		if err != nil || selected != nil {
			return selected, err
		}
	}
}

func (a *analyzer) selectRegistration(pkg string, f *packageFile, rule *rule, want label) (*resolvedToolchain, error) {
	for _, text := range rule.targetSettings {
		setting, err := a.parseLabel(pkg, text)
		if err != nil {
			return nil, err
		}
		p := loader{a: a, pkg: pkg, conditions: f.conditions, rules: f.rules, configured: true}
		matches, err := p.condition(setting)
		if err != nil {
			return nil, err
		}
		if !matches {
			return nil, nil
		}
	}
	impl, err := a.parseLabel(pkg, rule.actual)
	if err != nil {
		return nil, err
	}
	// The registration's toolchain attribute is a NODEP_LABEL. Selection
	// can reach a private implementation in another package or repo;
	// normal visibility still applies to its own dependencies.
	t, err := a.resolve(impl, impl.pkg)
	if err != nil {
		// An unavailable C++ implementation cannot provide a compiler
		// for optional consumers (e.g. rules_go's cgo probe). Preserve
		// the selected registration and error for mandatory consumers.
		// Never mask errors inside a supported rule or pick host GCC
		// instead of the explicitly registered toolchain.
		var unsupported unsupportedDeclaration
		if want == cppToolchainType && errors.As(err, &unsupported) &&
			a.files[impl.pkg] != nil && a.files[impl.pkg].rules[impl.name] == unsupported.rule {
			return &resolvedToolchain{impl: impl, info: starlark.None, unavailable: err}, nil
		}
		return nil, err
	}
	info := t.providers[toolchainInfo.key]
	if info == nil {
		return nil, fmt.Errorf("%s does not provide ToolchainInfo", impl)
	}
	return &resolvedToolchain{info: info, impl: impl, target: t}, nil
}

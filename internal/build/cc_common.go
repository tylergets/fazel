package build

import (
	"fmt"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var cppToolchainType = label{"external/bazel_tools/tools/cpp", "toolchain_type"}
var ccToolchainInfo = &provider{key: "CcToolchainInfo"}

// With the local GCC toolchain no custom allocator, libc or profile
// (including its optional unzip tool) was selected.
func unsetCppLabel(field starlark.Value) bool {
	name, _ := starlark.AsString(field)
	switch name {
	case "custom_malloc", "libc_top", "zipper", "fdo_optimize", "xbinary_fdo", "fdo_profile", "cs_fdo_profile",
		"fdo_prefetch_hints", "propeller_optimize", "memprof_profile", "proto_profile_path":
		return true
	}
	return false
}

func (a *analyzer) cppFragment() starlark.Value {
	return record("cpp", starlark.StringDict{
		"copts": starlark.NewList(nil), "conlyopts": starlark.NewList(nil),
		"cxxopts":            stringList(a.opts.Cxxopts).list(),
		"linkopts":           starlark.NewList(nil),
		"custom_malloc":      starlark.None,
		"generate_llvm_lcov": constantBuiltin("generate_llvm_lcov", starlark.False),
		"dynamic_mode":       constantBuiltin("dynamic_mode", starlark.String("OFF")),
		"strip_opts":         constantBuiltin("strip_opts", starlark.NewList(nil)),
		"start_end_lib":      constantBuiltin("start_end_lib", starlark.True),
		"incompatible_remove_legacy_whole_archive":    constantBuiltin("incompatible_remove_legacy_whole_archive", starlark.True),
		"should_strip_binaries":                       constantBuiltin("should_strip_binaries", starlark.Bool(a.opts.Mode == "fastbuild" || a.isExec())),
		"compilation_mode":                            constantBuiltin("compilation_mode", starlark.String(a.opts.Mode)),
		"force_pic":                                   constantBuiltin("force_pic", starlark.False),
		"fission_active_for_current_compilation_mode": constantBuiltin("fission_active_for_current_compilation_mode", starlark.False),
		"process_headers_in_dependencies":             constantBuiltin("process_headers_in_dependencies", starlark.False),
		"save_temps":                                  constantBuiltin("save_temps", starlark.False),
		"save_feature_state":                          constantBuiltin("save_feature_state", starlark.False),
		"should_generate_dotd_files":                  constantBuiltin("should_generate_dotd_files", starlark.True),
		"grte_top":                                    constantBuiltin("grte_top", starlark.None),
		"apple_generate_dsym":                         starlark.False, "_dont_enable_host_nonhost": starlark.True,
		"fdo_instrument":                         constantBuiltin("fdo_instrument", starlark.None),
		"cs_fdo_instrument":                      constantBuiltin("cs_fdo_instrument", starlark.None),
		"fdo_path":                               constantBuiltin("fdo_path", starlark.None),
		"cs_fdo_path":                            constantBuiltin("cs_fdo_path", starlark.None),
		"proto_profile":                          constantBuiltin("proto_profile", starlark.True),
		"propeller_optimize_absolute_cc_profile": constantBuiltin("propeller_optimize_absolute_cc_profile", starlark.None),
		"propeller_optimize_absolute_ld_profile": constantBuiltin("propeller_optimize_absolute_ld_profile", starlark.None),
		"_fdo_prefetch_hints_label":              starlark.None,
	})
}

// Native commands use bare tool names; Starlark gets the absolute path.
// Track both forms and validate the search on every analysis cache hit.
func (a *analyzer) ccTool(name string) (string, error) {
	if path := a.graph.CCTools[name]; path != "" {
		return path, nil
	}
	path, digest, err := findRepoTool(repositoryToolPath(a.graph.RepoEnv), name, a.store.Dir)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("tool %s not in action PATH", name)
	}
	if a.graph.RepoWhich == nil {
		a.graph.RepoWhich = map[string]string{}
	}
	if a.graph.CCTools == nil {
		a.graph.CCTools = map[string]string{}
	}
	a.graph.RepoWhich[name] = digest
	a.graph.CCTools[name] = path
	return path, nil
}

// Look up native tools only for materialized actions: a consumer linking
// object groups does not need ar, even if a dependency declared an archive.
func (a *analyzer) bindCCTools() error {
	for i := range a.graph.Actions {
		act := &a.graph.Actions[i]
		if len(act.Args) != 0 && (act.Args[0] == "gcc" || act.Args[0] == "ar") {
			if _, err := a.ccTool(act.Args[0]); err != nil {
				return err
			}
			if a.graph.CCTools["gcc"] != "" && a.graph.CCTools["ar"] != "" {
				break
			}
		}
	}
	return nil
}

func (a *analyzer) localGCC() (*resolvedToolchain, error) {
	if !a.targetCompatible("", []string{"@platforms//cpu:x86_64", "@platforms//os:linux"}) {
		return nil, nil
	}
	// cpu is the selected toolchain's target, not a transition's --cpu.
	fields := starlark.StringDict{
		"all_files": &fileSet{}, "cpu": starlark.String("k8"), "compiler": starlark.String("gcc"),
		"libc": starlark.String("glibc"), "sysroot": starlark.None,
		"target_gnu_system_name": starlark.String("local"),
	}
	for _, tool := range []string{"gcc", "ar"} {
		path, err := a.ccTool(tool)
		if err != nil {
			return nil, err
		}
		field := "compiler_executable"
		if tool == "ar" {
			field = "ar_executable"
		}
		fields[field] = starlark.String(path)
	}
	providers := starlark.StringDict{}
	for _, name := range []string{"static_runtime_lib", "dynamic_runtime_lib", "needs_pic_for_dynamic_libraries"} {
		fields[name] = starlark.NewBuiltin(name, ccRuntimeSetting)
	}
	if strings.HasPrefix(a.bazelVersion, "9.") {
		if err := a.gccConfiguration(fields, providers); err != nil {
			return nil, err
		}
	}
	cc := starlarkstruct.FromStringDict(ccToolchainInfo, fields)
	info := starlarkstruct.FromStringDict(toolchainInfo, starlark.StringDict{
		"cc_provider_in_toolchain": starlark.True, "cc": cc,
	})
	providers[ccToolchainInfo.key], providers[toolchainInfo.key] = cc, info
	return &resolvedToolchain{info: info, target: target{providers: providers}}, nil
}

func ccResolutionEnabled(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	return starlark.True, starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx)
}

type featureConfiguration struct {
	toolchain   *starlarkstruct.Struct
	mode        string
	features    ccFeatures
	requested   stringList
	unsupported stringList
	paths       *starlark.Dict
}

func (*featureConfiguration) Type() string         { return "FeatureConfiguration" }
func (*featureConfiguration) String() string       { return "<FeatureConfiguration>" }
func (*featureConfiguration) Freeze()              {}
func (*featureConfiguration) Truth() starlark.Bool { return true }
func (*featureConfiguration) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: FeatureConfiguration")
}

func configureFeatures(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	c := &featureConfiguration{features: gccDefaults}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx, "cc_toolchain", &c.toolchain,
		"requested_features?", &c.requested, "unsupported_features?", &c.unsupported); err != nil {
		return nil, err
	}
	if c.toolchain.Constructor() != ccToolchainInfo {
		return nil, fmt.Errorf("expected local CcToolchainInfo")
	}
	c.mode = ctx.actions.analyzer.opts.Mode
	// Only toolchain features are visible through is_enabled. A BUILD
	// feature such as no_copts_tokenization is handled by the rule itself.
	for _, name := range c.requested {
		c.features |= featureNames[name] & (gccDefaults | warningsAsErrors)
	}
	for _, name := range c.unsupported {
		switch name {
		case "compiler_input_flags", "compiler_output_flags", "archiver_flags", "user_compile_flags", "unfiltered_compile_flags", "strip_debug_symbols":
			return nil, fmt.Errorf("the GCC toolchain unconditionally implies feature %q", name)
		}
		c.features &^= featureNames[name]
	}
	return c, nil
}

func (c *featureConfiguration) enabled(name string) bool {
	if slices.Contains(c.unsupported, name) {
		return false
	}
	switch name {
	case "fastbuild":
		return c.features&modernGCC != 0 && slices.Contains(c.requested, name)
	case "set_soname":
		return c.features&modernGCC != 0
	case "opt", "dbg", "static_link_cpp_runtimes":
		return c.mode == name || slices.Contains(c.requested, name)
	case "pic", "supports_pic", "user_compile_flags", "unfiltered_compile_flags",
		"compiler_input_flags", "compiler_output_flags", "dependency_file", "include_paths",
		"preprocessor_defines", "supports_dynamic_linker", "archiver_flags", "archive_param_file",
		"default_link_flags", "gcc_quoting_for_param_files", "sysroot", "includes", "strip_debug_symbols":
		return true
	}
	return c.features&featureNames[name] != 0
}

func (*featureConfiguration) AttrNames() []string { return []string{"is_enabled", "is_requested"} }
func (c *featureConfiguration) Attr(method string) (starlark.Value, error) {
	if method != "is_enabled" && method != "is_requested" {
		return nil, nil
	}
	return starlark.NewBuiltin(method, func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name string
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "feature_name", &name); err != nil {
			return nil, err
		}
		if method == "is_requested" {
			return starlark.Bool(slices.Contains(c.requested, name)), nil
		}
		return starlark.Bool(c.enabled(name)), nil
	}), nil
}

func ccEnabled(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var c *featureConfiguration
	var name string
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "feature_configuration", &c, "feature_name", &name); err != nil {
		return nil, err
	}
	return starlark.Bool(c.enabled(name)), nil
}

type toolchainVariables struct {
	source, output, depfile string
	stripInput              string
	flags                   stringList
	pic, archive            bool
	preprocessor            *ccPreprocessor
	link                    *gccLinkVariables
}

func (*toolchainVariables) Type() string         { return "CcToolchainVariables" }
func (*toolchainVariables) String() string       { return "<CcToolchainVariables>" }
func (*toolchainVariables) Freeze()              {}
func (*toolchainVariables) Truth() starlark.Bool { return true }
func (*toolchainVariables) Hash() (uint32, error) {
	return 0, fmt.Errorf("unhashable: CcToolchainVariables")
}

func ccVariables(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var c *featureConfiguration
	var cc *starlarkstruct.Struct
	v := &toolchainVariables{archive: fn.Name() == "create_link_variables"}
	params := []any{"cc_toolchain", &cc, "feature_configuration", &c, "output_file??", &v.output}
	linker := true
	var dynamic bool
	var defines *fileSet
	var p ccPreprocessor
	if v.archive {
		params = append(params, "is_using_linker?", &linker, "is_linking_dynamic_library?", &dynamic)
	} else {
		params = append(params, "source_file??", &v.source, "user_compile_flags??", &v.flags, "use_pic?", &v.pic,
			"preprocessor_defines??", &defines, "include_directories??", &p.normal,
			"quote_include_directories??", &p.quote, "system_include_directories??", &p.system)
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	if cc != c.toolchain {
		return nil, fmt.Errorf("feature configuration belongs to another toolchain")
	}
	if v.archive && linker {
		// The action name selects -shared. With no user link flags the
		// dynamic-library switch doesn't change any of the GCC variables.
		v.link = &gccLinkVariables{output: v.output, libraries: starlark.Tuple{}}
	}
	if defines != nil {
		for _, item := range defines.flatten() {
			define, ok := starlark.AsString(item)
			if !ok {
				return nil, fmt.Errorf("expected a depset of preprocessor definition strings")
			}
			p.defines = append(p.defines, define)
		}
	}
	if err := v.setPreprocessor(&p); err != nil {
		return nil, err
	}
	return v, nil
}

// Both APIs keep transitive include paths as depsets until command expansion.
type ccPreprocessor struct {
	defines, includes     stringList
	quote, normal, system *fileSet
}

func (v *toolchainVariables) setPreprocessor(p *ccPreprocessor) error {
	for _, dirs := range []*fileSet{p.quote, p.normal, p.system} {
		if dirs != nil && dirs.Truth() && dirs.elementType != "string" {
			return fmt.Errorf("expected a depset of include path strings")
		}
	}
	if p.quote != nil || p.normal != nil || p.system != nil || p.defines != nil || p.includes != nil {
		v.preprocessor = p
	}
	return nil
}

func (p *ccPreprocessor) appendFlags(flags stringList, c *featureConfiguration) stringList {
	if c.enabled("preprocessor_defines") {
		for _, define := range p.defines {
			flags = append(flags, "-D"+define)
		}
	}
	if c.enabled("includes") {
		for _, include := range p.includes {
			flags = append(flags, "-include", include)
		}
	}
	if c.enabled("include_paths") {
		for _, group := range []struct {
			dirs   *fileSet
			option string
		}{
			{p.quote, "-iquote"}, {p.normal, "-I"}, {p.system, "-isystem"},
		} {
			if group.dirs == nil {
				continue
			}
			for _, item := range group.dirs.flatten() {
				dir, _ := starlark.AsString(item)
				if group.option == "-I" {
					flags = append(flags, "-I"+dir)
				} else {
					flags = append(flags, group.option, dir)
				}
			}
		}
	}
	return flags
}

func ccAction(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var c *featureConfiguration
	var action string
	var v *toolchainVariables
	params := []any{"feature_configuration", &c, "action_name", &action}
	if fn.Name() == "get_environment_variables" || fn.Name() == "get_memory_inefficient_command_line" {
		params = append(params, "variables", &v)
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	// The local GCC configuration has no sysroot or other flags for the
	// synthetic action rules_cc expands when constructing $(CC_FLAGS).
	if action == "cc-flags-make-variable" && fn.Name() == "get_memory_inefficient_command_line" {
		return starlark.NewList(nil), nil
	}
	archive := action == "c++-link-static-library"
	link := action == "c++-link-nodeps-dynamic-library" || action == "c++-link-dynamic-library" || action == "c++-link-executable"
	strip := action == "strip" && c.paths != nil
	known := archive || link || strip || action == "c-compile" || action == "c++-compile"
	if fn.Name() == "action_is_enabled" {
		return starlark.Bool(known), nil
	}
	// rules_go queries these even on Linux. GCC has no corresponding
	// action configs, so no flags or environment, and no tool to return.
	if action == "objc-compile" || action == "objc++-compile" {
		switch fn.Name() {
		case "get_environment_variables":
			return starlark.NewDict(0), nil
		case "get_memory_inefficient_command_line":
			return starlark.NewList(nil), nil
		}
	}
	if !known {
		return nil, fmt.Errorf("unsupported C++ toolchain action %q", action)
	}
	if fn.Name() == "get_execution_requirements" {
		return starlark.NewList(nil), nil
	}
	if v == nil {
		if c.paths != nil {
			tool := "gcc"
			if archive {
				tool = "ar"
			} else if strip {
				tool = "strip"
			}
			path, _, err := c.paths.Get(starlark.String(tool))
			return path, err
		}
		if archive {
			return c.toolchain.Attr("ar_executable")
		}
		return c.toolchain.Attr("compiler_executable")
	}
	valid := v.archive == archive && !link
	if v.link != nil {
		valid = archive || link
	}
	if !valid || strip != (v.stripInput != "") {
		return nil, fmt.Errorf("wrong variables for %s", action)
	}
	if fn.Name() == "get_environment_variables" {
		env := starlark.NewDict(1)
		if (archive || link) && c.paths == nil {
			env.SetKey(starlark.String("ZERO_AR_DATE"), starlark.String("1"))
		}
		return env, nil
	}
	var flags stringList
	if strip {
		return stringList{"-S", "-p", "-o", v.output, v.stripInput}.list(), nil
	}
	if v.link != nil {
		flags, err := v.link.flags(c, action)
		if err != nil {
			return nil, err
		}
		if v.link.param != "" {
			flags = append(flags, "@"+v.link.param)
		}
		return flags.list(), nil
	} else if archive {
		flags = append(flags, "rcsD")
		if v.output != "" {
			flags = append(flags, v.output)
		}
	} else {
		flags = v.compileFlags(flags, c, action == "c++-compile")
	}
	return flags.list(), nil
}

func (v *toolchainVariables) compileFlags(flags stringList, c *featureConfiguration, cxx bool) stringList {
	mode := "fastbuild"
	if c.enabled("opt") {
		mode = "opt"
	} else if c.enabled("dbg") {
		mode = "dbg"
	}
	flags = gccCompileFlags(flags, mode, c.features, cxx, v.pic && c.enabled("pic"), v.output, v.depfile)
	if v.preprocessor != nil {
		flags = v.preprocessor.appendFlags(flags, c)
	}
	flags = append(flags, v.flags...)
	return gccCompileFiles(flags, c.features, v.source, v.output)
}

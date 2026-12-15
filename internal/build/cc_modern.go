package build

import (
	"fmt"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// rules_cc wraps its private entry points in one or more Starlark
// functions. Check the package of the caller beyond those wrappers, not
// the package of the configured target or the wrapper itself.
func ccCheckPrivateAPI(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var allowlist *starlark.List
	depth := 1
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "allowlist", &allowlist, "depth?", &depth); err != nil {
		return nil, err
	}
	if depth < 0 || depth >= thread.CallStackDepth()-1 {
		return nil, fmt.Errorf("missing caller for private C++ API")
	}
	a := thread.Local("analyzer").(*analyzer)
	name := thread.CallFrame(depth + 1).Pos.Filename()
	if from, ok := a.modulePkgs[name]; ok {
		repo, pkg := splitRepository(from)
		for item := range allowlist.Elements() {
			pair, ok := item.(starlark.Tuple)
			if !ok || len(pair) != 2 {
				return nil, fmt.Errorf("expected (repository, package) in C++ allowlist")
			}
			module, okRepo := starlark.AsString(pair[0])
			base, okPkg := starlark.AsString(pair[1])
			if !okRepo || !okPkg {
				return nil, fmt.Errorf("expected string repository and package in C++ allowlist")
			}
			if repo != module && (module == "" || a.repos == nil || repo != a.repos.moduleRepo(module)) {
				continue
			}
			if base == "" || pkg == base || strings.HasPrefix(pkg, base+"/") {
				return starlark.None, nil
			}
		}
	}
	return nil, fmt.Errorf("%s cannot use private API", name)
}

// On Bazel 9 rules_cc selects features and constructs variables in
// Starlark. Supply the local C++ configuration and the primitives used by
// that implementation, including the tool paths for cc_toolchain_alias.
func (a *analyzer) gccConfiguration(fields, providers starlark.StringDict) error {
	paths := starlark.NewDict(6)
	vars := starlark.NewDict(13)
	for _, tool := range []struct{ name, variable string }{
		{"gcc", "CC"}, {"ar", "AR"}, {"ld", "LD"}, {"nm", "NM"}, {"strip", "STRIP"}, {"objcopy", "OBJCOPY"},
	} {
		path, err := a.ccTool(tool.name)
		if err != nil {
			return err
		}
		paths.SetKey(starlark.String(tool.name), starlark.String(path))
		vars.SetKey(starlark.String(tool.variable), starlark.String(path))
	}
	paths.Freeze()
	fields["_tool_paths"] = paths
	fields["_abi"], fields["_abi_glibc_version"] = starlark.String("local"), starlark.String("local")
	fields["_crosstool_top_path"] = starlark.String("external/" + a.repos.moduleRepo("rules_cc") + "+cc_configure_extension+local_config_cc")
	fields["_all_files_including_libc"] = fields["all_files"]
	fields["_cpp_configuration"] = a.cppFragment()
	fields["_is_tool_configuration"] = starlark.Bool(a.isExec())
	fields["_stamp_binaries"] = starlark.False
	fields["_supports_param_files"] = starlark.True
	fields["_ar_files"], fields["_linker_files"] = fields["all_files"], fields["all_files"]
	fields["_strip_files"] = fields["all_files"]
	fields["_solib_dir"] = starlark.String("_solib_k8")
	fields["_build_variables_dict"] = starlark.NewDict(0)
	fields["_if_so_builder"] = starlark.None
	for _, name := range []string{"static_runtime_lib", "dynamic_runtime_lib", "needs_pic_for_dynamic_libraries"} {
		fields[name] = starlark.NewBuiltin(name, ccRuntimeSetting)
	}
	fields["_supports_header_parsing"] = starlark.False
	fields["_cc_info"] = record("CcInfo", starlark.StringDict{
		"compilation_context": gccCompilationContext,
	})
	fields["_fdo_context"] = record("FdoContext", nil)
	fields["_build_variables"] = &toolchainVariables{}
	fields["_default_features_and_action_configs"] = gccFeatureDefaults.list()
	fields["_toolchain_features"] = record("CcToolchainFeatures", starlark.StringDict{
		"configure_features": starlark.NewBuiltin("configure_features", configureGCC).BindReceiver(paths),
	})
	fields["_legacy_cc_flags_make_variable"] = starlark.String("")
	extra := starlark.NewDict(2)
	extra.SetKey(starlark.String("STACK_FRAME_UNLIMITED"), starlark.String(""))
	extra.SetKey(starlark.String("CC_FLAGS"), starlark.String(" "))
	extra.Freeze()
	fields["_additional_make_variables"] = extra

	// The alias uses the fields above to compute its own provider. The
	// selected toolchain exposes the same variables directly to rules.
	for _, pair := range extra.Items() {
		vars.SetKey(pair[0], pair[1])
	}
	vars.SetKey(starlark.String("ABI"), fields["_abi"])
	vars.SetKey(starlark.String("ABI_GLIBC_VERSION"), fields["_abi_glibc_version"])
	vars.SetKey(starlark.String("C_COMPILER"), fields["compiler"])
	vars.SetKey(starlark.String("CROSSTOOLTOP"), fields["_crosstool_top_path"])
	vars.SetKey(starlark.String("GLIBC_VERSION"), fields["libc"])
	vars.Freeze()
	providers[templateVariableInfo.key] = starlarkstruct.FromStringDict(templateVariableInfo, starlark.StringDict{"variables": vars})
	return nil
}

var gccFeatureDefaults = stringList{
	"default_compile_flags", "default_link_flags", "default_link_libs",
	"supports_start_end_lib", "random_seed", "pic", "supports_pic",
	"include_paths", "includes", "preprocessor_defines", "dependency_file",
	"supports_dynamic_linker", "archive_param_file", "gcc_quoting_for_param_files", "sysroot",
	"set_soname",
}

// rules_cc already removed unsupported features from the request. Action
// configs still imply the compiler and archiver flags unconditionally.
func configureGCC(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	c := &featureConfiguration{features: modernGCC, paths: fn.Receiver().(*starlark.Dict)}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "requested_features", &c.requested); err != nil {
		return nil, err
	}
	for _, name := range c.requested {
		c.features |= featureNames[name] & (gccDefaults | warningsAsErrors)
	}
	for _, name := range gccFeatureDefaults {
		if !slices.Contains(c.requested, name) {
			c.unsupported = append(c.unsupported, name)
		}
	}
	return c, nil
}

func ccStringSequence(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var values stringList
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "values", &values); err != nil {
		return nil, err
	}
	list := values.list()
	list.Freeze()
	return list, nil
}

func ccVariableSet(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var dict *starlark.Dict
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "vars", &dict); err != nil {
		return nil, err
	}
	v := &toolchainVariables{}
	var pic starlark.Value
	var p ccPreprocessor
	var framework *fileSet
	var strip stringList
	items := dict.Items()
	isLink := false
	for _, item := range items {
		if _, ok := starlark.AsString(item[0]); !ok {
			return nil, fmt.Errorf("expected a string toolchain variable name")
		}
		// Public create_compile_variables accepts strings. The Starlark
		// compiler passes the declared File values to the same primitive.
		if file, ok := item[1].(*ruleFile); ok {
			item[1] = starlark.String(file.name)
		}
		if item[0] == starlark.String("libraries_to_link") {
			isLink = true
		}
	}
	if isLink {
		return gccLinkVariableSet(items)
	}
	if err := starlark.UnpackArgs(fn.Name(), nil, items,
		"source_file?", &v.source, "output_file?", &v.output, "dependency_file?", &v.depfile, "pic?", &pic, "user_compile_flags?", &v.flags,
		"includes?", &p.includes, "preprocessor_defines?", &p.defines,
		"quote_include_paths?", &p.quote, "include_paths?", &p.normal, "system_include_paths?", &p.system,
		"framework_include_paths?", &framework, "stripopts?", &strip, "input_file?", &v.stripInput); err != nil {
		return nil, err
	}
	v.pic = pic != nil
	if len(strip) != 0 {
		return nil, fmt.Errorf("strip options are unsupported")
	}
	if framework != nil && framework.Truth() {
		return nil, fmt.Errorf("GCC framework include paths are unsupported")
	}
	if err := v.setPreprocessor(&p); err != nil {
		return nil, err
	}
	return v, nil
}

func combineCCVariables(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var out toolchainVariables
	if len(kwargs) != 0 || len(args) == 0 {
		return nil, fmt.Errorf("%s expects positional variable sets", fn.Name())
	}
	for _, arg := range args {
		v, ok := arg.(*toolchainVariables)
		if !ok {
			return nil, fmt.Errorf("expected CcToolchainVariables, got %s", arg.Type())
		}
		if v.source != "" {
			out.source = v.source
		}
		if v.output != "" {
			out.output = v.output
		}
		if v.depfile != "" {
			out.depfile = v.depfile
		}
		if v.stripInput != "" {
			out.stripInput = v.stripInput
		}
		if v.flags != nil {
			out.flags = v.flags
		}
		if v.preprocessor != nil {
			out.preprocessor = v.preprocessor
		}
		out.pic = out.pic || v.pic
	}
	return &out, nil
}

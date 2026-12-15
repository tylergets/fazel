package build

import (
	"fmt"
	"slices"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var cppToolchainType = label{"external/bazel_tools/tools/cpp", "toolchain_type"}
var ccToolchainInfo = &provider{key: "CcToolchainInfo"}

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
			if len(a.graph.CCTools) == 2 {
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
	fields := starlark.StringDict{"all_files": &fileSet{}, "cpu": starlark.String("k8")}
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
	cc := starlarkstruct.FromStringDict(ccToolchainInfo, fields)
	info := starlarkstruct.FromStringDict(toolchainInfo, starlark.StringDict{
		"cc_provider_in_toolchain": starlark.True, "cc": cc,
	})
	return &resolvedToolchain{info: info, target: target{providers: starlark.StringDict{
		ccToolchainInfo.key: cc, toolchainInfo.key: info,
	}}}, nil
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
		case "compiler_input_flags", "compiler_output_flags", "archiver_flags", "user_compile_flags", "unfiltered_compile_flags":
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
	case "opt", "dbg", "static_link_cpp_runtimes":
		return c.mode == name || slices.Contains(c.requested, name)
	case "pic", "supports_pic", "user_compile_flags", "unfiltered_compile_flags",
		"compiler_input_flags", "compiler_output_flags", "dependency_file", "include_paths",
		"preprocessor_defines", "supports_dynamic_linker", "archiver_flags", "archive_param_file",
		"default_link_flags", "gcc_quoting_for_param_files", "sysroot", "includes":
		return true
	}
	return c.features&featureNames[name] != 0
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
	source, output string
	flags          stringList
	pic, archive   bool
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
	if v.archive {
		params = append(params, "is_using_linker?", &linker)
	} else {
		params = append(params, "source_file??", &v.source, "user_compile_flags??", &v.flags, "use_pic?", &v.pic)
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	if cc != c.toolchain {
		return nil, fmt.Errorf("feature configuration belongs to another toolchain")
	}
	if v.archive && linker {
		return nil, fmt.Errorf("only static archive link variables are supported")
	}
	return v, nil
}

func ccAction(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var c *featureConfiguration
	var action string
	var v *toolchainVariables
	params := []any{"feature_configuration", &c, "action_name", &action}
	if fn.Name() != "get_tool_for_action" {
		params = append(params, "variables", &v)
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	archive := action == "c++-link-static-library"
	if !archive && action != "c-compile" && action != "c++-compile" {
		return nil, fmt.Errorf("unsupported C++ toolchain action %q", action)
	}
	if v == nil {
		if archive {
			return c.toolchain.Attr("ar_executable")
		}
		return c.toolchain.Attr("compiler_executable")
	}
	if v.archive != archive {
		return nil, fmt.Errorf("wrong variables for %s", action)
	}
	if fn.Name() == "get_environment_variables" {
		env := starlark.NewDict(1)
		if archive {
			env.SetKey(starlark.String("ZERO_AR_DATE"), starlark.String("1"))
		}
		return env, nil
	}
	var flags stringList
	if archive {
		flags = append(flags, "rcsD")
		if v.output != "" {
			flags = append(flags, v.output)
		}
	} else {
		mode := "fastbuild"
		if c.enabled("opt") {
			mode = "opt"
		} else if c.enabled("dbg") {
			mode = "dbg"
		}
		flags = gccCompileFlags(flags, mode, c.features, action == "c++-compile", v.pic && c.enabled("pic"), v.output)
		flags = append(flags, v.flags...)
		flags = gccCompileFiles(flags, c.features, v.source, v.output)
	}
	return flags.list(), nil
}

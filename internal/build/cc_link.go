package build

import (
	"crypto/sha256"
	"fmt"
	"path"
	"strings"

	"go.starlark.net/starlark"
)

func ccRuntimeSetting(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var c *featureConfiguration
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "feature_configuration", &c); err != nil {
		return nil, err
	}
	if fn.Name() == "needs_pic_for_dynamic_libraries" {
		return starlark.Bool(c.enabled("supports_pic")), nil
	}
	// Local GCC obtains runtime libraries from its default linker search path.
	return &fileSet{}, nil
}

func ccSolibName(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &name); err != nil {
		return nil, err
	}
	return starlark.String(shortSolibName(name)), nil
}

func shortSolibName(name string) string {
	if len(name) > 255 {
		return fmt.Sprintf("%x%s", sha256.Sum256([]byte(name)), path.Ext(name))
	}
	return name
}

var solibEscaper = strings.NewReplacer("_", "_U", "/", "_S", "\\", "_B", ":", "_C", "@", "_A")

// Bazel's SolibSymlinkAction embeds the library's root-relative path
// and, for transitioned builds, the configuration suffix.
func solibPath(binPrefix, library string) string {
	prefix := "lib"
	if _, transition, ok := strings.Cut(strings.TrimSuffix(binPrefix, "/bin/"), "ST-"); ok {
		prefix += "ST-" + transition + "_"
	}
	name := prefix + solibEscaper.Replace(strings.TrimPrefix(library, binPrefix))
	return binPrefix + "_solib_k8/" + shortSolibName(name)
}

func ccLinkSequence(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var values *starlark.List
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &values); err != nil {
		return nil, err
	}
	values.Freeze()
	return values, nil
}

// rules_cc has already selected the PIC variant, collected libraries in link
// order and chosen between archives and object groups. Only expand GCC flags.
type gccLinkVariables struct {
	output, soname, param string
	strip                 bool
	libraries             starlark.Iterable
	search, runtime, user stringList
}

func gccLinkVariableSet(items []starlark.Tuple) (starlark.Value, error) {
	v := new(gccLinkVariables)
	var strip, search, runtime, user starlark.Value
	var test bool
	var generate, builder, input, output string
	if err := starlark.UnpackArgs("cc_toolchain_variables", nil, items,
		"libraries_to_link", &v.libraries, "user_link_flags", &user,
		"library_search_directories", &search, "runtime_library_search_directories", &runtime,
		"output_execpath?", &v.output, "runtime_solib_name?", &v.soname,
		"strip_debug_symbols?", &strip, "is_cc_test?", &test, "linker_param_file?", &v.param,
		"generate_interface_library?", &generate, "interface_library_builder_path?", &builder,
		"interface_library_input_path?", &input, "interface_library_output_path?", &output); err != nil {
		return nil, err
	}
	if generate != "" && generate != "no" {
		return nil, fmt.Errorf("unsupported interface library generation")
	}
	v.strip = strip != nil
	for _, group := range []struct {
		value starlark.Value
		dst   *stringList
	}{{search, &v.search}, {runtime, &v.runtime}, {user, &v.user}} {
		seq, err := sequence(group.value)
		if err != nil {
			return nil, err
		}
		for item := range starlark.Elements(seq) {
			s, ok := starlark.AsString(item)
			if !ok {
				return nil, fmt.Errorf("expected a string link variable, got %s", item.Type())
			}
			*group.dst = append(*group.dst, s)
		}
	}
	return &toolchainVariables{link: v}, nil
}

func (v *gccLinkVariables) flags(c *featureConfiguration, action string) (stringList, error) {
	var flags stringList
	archive := action == "c++-link-static-library"
	shared := action == "c++-link-nodeps-dynamic-library" || action == "c++-link-dynamic-library"
	if archive && v.output != "" {
		flags = append(flags, "rcsD", v.output)
	} else if !archive {
		if shared {
			flags = append(flags, "-shared")
		} else if action != "c++-link-executable" {
			return nil, fmt.Errorf("unsupported GCC link action %q", action)
		}
		if v.output != "" {
			flags = append(flags, "-o", v.output)
		}
		for _, dir := range v.runtime {
			flags = append(flags, "-Xlinker", "-rpath", "-Xlinker", "$ORIGIN/"+dir)
		}
		for _, dir := range v.search {
			flags = append(flags, "-L"+dir)
		}
		if v.strip {
			flags = append(flags, "-Wl,-S")
		}
		if c.enabled("default_link_flags") {
			var gcc starlark.Value
			if c.paths != nil {
				gcc, _, _ = c.paths.Get(starlark.String("gcc"))
			} else {
				gcc, _ = c.toolchain.Attr("compiler_executable")
			}
			flags = appendGCCLinkFlags(flags, path.Dir(string(gcc.(starlark.String))), c.enabled("opt"))
		}
	}
	flags, err := v.appendLibraries(flags, archive)
	if err != nil {
		return nil, err
	}
	if !archive {
		flags = appendGCCLinkLibs(append(flags, v.user...), c.features)
		if shared && v.soname != "" && c.enabled("set_soname") {
			flags = append(flags, "-Xlinker", "-soname", "-Xlinker", v.soname)
		}
	}
	return flags, nil
}

func (v *gccLinkVariables) appendLibraries(flags stringList, archive bool) (stringList, error) {
	for item := range starlark.Elements(v.libraries) {
		lib, ok := item.(starlark.HasAttrs)
		if !ok {
			return nil, fmt.Errorf("expected library to link, got %s", item.Type())
		}
		kind, _ := lib.Attr("type")
		whole, _ := lib.Attr("is_whole_archive")
		if kind == starlark.String("object_file_group") {
			files, _ := lib.Attr("object_files")
			objects, ok := files.(starlark.Tuple)
			if !ok {
				return nil, fmt.Errorf("expected object files")
			}
			group := !archive && whole != starlark.True
			if group {
				flags = append(flags, "-Wl,--start-lib")
			}
			for _, obj := range objects {
				file, ok := obj.(*ruleFile)
				if !ok || file.directory {
					return nil, fmt.Errorf("expected object file, got %s", obj)
				}
				flags = append(flags, file.name)
			}
			if group {
				flags = append(flags, "-Wl,--end-lib")
			}
			continue
		}
		value, _ := lib.Attr("name")
		name, ok := starlark.AsString(value)
		if !ok {
			return nil, fmt.Errorf("expected library name")
		}
		switch kind {
		case starlark.String("object_file"), starlark.String("interface_library"):
			flags = append(flags, name)
		case starlark.String("static_library"):
			if whole == starlark.True {
				flags = append(flags, "-Wl,-whole-archive", name, "-Wl,-no-whole-archive")
			} else {
				flags = append(flags, name)
			}
		case starlark.String("dynamic_library"):
			flags = append(flags, "-l"+name)
		case starlark.String("versioned_dynamic_library"):
			flags = append(flags, "-l:"+name)
		default:
			return nil, fmt.Errorf("unknown library type %v", kind)
		}
	}
	return flags, nil
}

func ccLinkArgs(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var c *featureConfiguration
	var action, format string
	var vars *toolchainVariables
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "feature_configuration", &c, "action_name", &action,
		"build_variables", &vars, "parameter_file_type??", &format); err != nil {
		return nil, err
	}
	if vars.link == nil || c.paths == nil {
		return nil, fmt.Errorf("expected local GCC link variables")
	}
	flags, err := vars.link.flags(c, action)
	if err != nil {
		return nil, err
	}
	result := &commandArgs{argChunk: argChunk{Values: flags}}
	if format != "" {
		switch format {
		case "GCC_QUOTED":
			result.Format = "shell"
		case "UNQUOTED":
			result.Format = "multiline"
		default:
			return nil, fmt.Errorf("unsupported linker response file type %q", format)
		}
		result.Param = &paramFile{Reference: argFormat{"@", ""}, Always: true}
	}
	return result, nil
}

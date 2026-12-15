package build

import (
	"fmt"
	"path"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// The local toolchain contributes no project headers or module maps.
// rules_cc merges this context with the compilation's own dependencies.
var gccCompilationContext = func() *starlarkstruct.Struct {
	fields := starlark.StringDict{"_module_map": starlark.None, "_header_info": headerLists{}.record()}
	for _, name := range []string{
		"defines", "local_defines", "headers", "includes", "local_includes", "quote_includes",
		"system_includes", "framework_includes", "external_includes", "validation_artifacts",
		"_virtual_to_original_headers", "_exporting_module_maps", "_exporting_module_map_files",
		"_non_code_inputs", "_transitive_modules", "_transitive_pic_modules", "_direct_module_maps",
		"_modules_info_files", "_pic_modules_info_files", "_module_files", "_pic_module_files",
	} {
		fields[name] = &fileSet{}
	}
	return record("CompilationContext", fields)
}()

func ccActionContext(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var actions *actionMethods
	var config *starlarkstruct.Struct
	var shareable bool
	if fn.Name() == "wrap_link_actions" {
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "actions", &actions, "build_config??", &config, "use_shareable_artifact_factory?", &shareable); err != nil {
			return nil, err
		}
		if shareable || config != nil && config != actions.ctx.actions.analyzer.config {
			return nil, fmt.Errorf("unsupported link output configuration")
		}
		return actions, nil
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "actions", &actions); err != nil {
		return nil, err
	}
	return actions.ctx, nil
}

func ccIsTree(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var file *ruleFile
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "file", &file); err != nil {
		return nil, err
	}
	return starlark.Bool(file.directory), nil
}

func ccPerFileOptions(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var cpp *starlarkstruct.Struct
	var file *ruleFile
	var label labelValue
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 3, &cpp, &file, &label); err != nil {
		return nil, err
	}
	// The local configuration has no --per_file_copt entries.
	return starlark.NewList(nil), nil
}

func ccArtifactName(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var cc *starlarkstruct.Struct
	var category, name string
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "cc_toolchain", &cc, "category", &category, "output_name", &name); err != nil {
		return nil, err
	}
	var suffix string
	switch category {
	case "EXECUTABLE":
	case "STATIC_LIBRARY", "ALWAYSLINK_STATIC_LIBRARY", "DYNAMIC_LIBRARY":
		dir, base := path.Split(name)
		name = dir + "lib" + base
		suffix = ".a"
		if category == "ALWAYSLINK_STATIC_LIBRARY" {
			suffix = ".lo"
		} else if category == "DYNAMIC_LIBRARY" {
			suffix = ".so"
		}
	case "PIC_FILE":
		suffix = ".pic"
	case "OBJECT_FILE":
		suffix = ".o"
	case "PIC_OBJECT_FILE":
		suffix = ".pic.o"
	case "INCLUDED_FILE_LIST":
		suffix = ".d"
	default:
		return nil, fmt.Errorf("unsupported C++ artifact category %q", category)
	}
	return starlark.String(name + suffix), nil
}

func ccDeclareObject(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	var l labelValue
	var name string
	var config *starlarkstruct.Struct
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "ctx", &ctx, "label", &l, "output_name", &name, "configuration", &config); err != nil {
		return nil, err
	}
	s := ctx.actions
	if l.pkg != s.owner.pkg || !validTargetName(name) || config != s.analyzer.config {
		return nil, fmt.Errorf("invalid compile output %q for %s", name, l)
	}
	return s.declare(path.Join("_objs", l.name, name), "declare_file")
}

// The same compilation context is shared by every source and PIC variant.
func (s *ruleActions) compileHeaders(compilation *starlarkstruct.Struct) (*compileHeaders, error) {
	value, err := compilation.Attr("headers")
	if err != nil {
		return nil, err
	}
	files, ok := value.(*fileSet)
	if !ok || files.elementType != "" {
		return nil, fmt.Errorf("expected a depset of headers")
	}
	if headers := s.headers[files]; headers != nil || !files.Truth() {
		return headers, nil
	}
	// flatten already deduplicates by path, so no second path index is needed.
	items := files.flatten()
	names := make([]string, len(items))
	for i, item := range items {
		file := item.(*ruleFile)
		if !s.available(file) || file.directory {
			return nil, fmt.Errorf("expected available header file, got %s", file)
		}
		names[i] = file.name
	}
	if s.headers == nil {
		s.headers = make(map[*fileSet]*compileHeaders)
	}
	headers := newCompileHeaders(names, nil)
	s.headers[files] = headers
	return headers, nil
}

// rules_cc chooses the sources, PIC variants, outputs and compiler variables.
// Use the same lazy producers and GCC dependency masks as native compilation.
func ccCompileAction(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx *ruleContext
	var compilation, cc, config *starlarkstruct.Struct
	var features *featureConfiguration
	var vars *toolchainVariables
	var src, out, dotd *ruleFile
	var extra, roots, outputs *starlark.List
	var pic, validate bool
	var toolchain labelText
	var progress string
	if err := starlark.UnpackArgs(fn.Name(), args, omitNone(kwargs),
		"action_construction_context", &ctx, "cc_compilation_context", &compilation,
		"cc_toolchain", &cc, "configuration", &config, "feature_configuration", &features,
		"compile_build_variables", &vars, "source", &src, "output_file", &out,
		"use_pic", &pic, "toolchain_type", &toolchain, "needs_include_validation", &validate,
		"additional_compilation_inputs", &extra, "additional_include_scanning_roots", &roots,
		"additional_outputs", &outputs, "dotd_file?", &dotd, "progress_message_prefix?", &progress); err != nil {
		return nil, err
	}
	s := ctx.actions
	if cc.Constructor() != ccToolchainInfo || config != s.analyzer.config || features.paths == nil {
		return nil, fmt.Errorf("expected the configured local C++ toolchain")
	}
	if src.directory || !s.available(src) || src.name != vars.source || out.name != vars.output || pic != vars.pic {
		return nil, fmt.Errorf("invalid compilation inputs or outputs for %s", src)
	}
	if roots.Len() != 0 || outputs.Len() != 0 {
		return nil, fmt.Errorf("unsupported scanning roots or extra compile outputs")
	}
	cxx := false
	switch path.Ext(src.name) {
	case ".c":
	case ".cc", ".cpp", ".cxx", ".C", ".c++":
		cxx = true
	default:
		return nil, fmt.Errorf("unsupported C/C++ source %s", src)
	}
	headers, err := s.compileHeaders(compilation)
	if err != nil {
		return nil, err
	}
	act := &action{Inputs: []string{src.name}, Args: vars.compileFlags(stringList{"gcc"}, features, cxx)}
	if dotd != nil {
		// GCC's dependency file is consumed inside the execution tree, not
		// published alongside the object or restored from the action cache.
		if d := s.outputs[dotd.name]; d.file != dotd || d.producer != nil || dotd.name != vars.depfile {
			return nil, fmt.Errorf("invalid dependency file %s", dotd)
		}
		s.outputs[dotd.name] = declaredOutput{dotd, act}
	} else if vars.depfile != "" {
		return nil, fmt.Errorf("undeclared dependency file %s", vars.depfile)
	}
	if headers != nil && dotd != nil && extra.Len() == 0 {
		act.Depfile, act.headers = dotd.name, headers
	} else {
		// Inputs outside the header closure must be keyed unconditionally.
		inputs, err := s.inputPaths(extra)
		if err != nil {
			return nil, err
		}
		act.Inputs = append(act.Inputs, inputs...)
		if headers != nil {
			act.Inputs = append(act.Inputs, headers.names...)
		}
	}
	return starlark.None, s.register(act, starlark.Tuple{out}, progress+"Compiling %{input}")
}

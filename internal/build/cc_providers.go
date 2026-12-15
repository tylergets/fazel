package build

import (
	"fmt"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var ccInfoProvider = &provider{key: "CcInfo"}
var libraryToLink = &provider{key: "LibraryToLink"}
var linkerInput = &provider{key: "LinkerInput"}
var emptyCompilationContext = record("CompilationContext", nil)

func createLibraryToLink(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var actions, cc *starlarkstruct.Struct
	var config *featureConfiguration
	var archive *ruleFile
	var alwayslink bool
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "actions", &actions, "feature_configuration", &config,
		"cc_toolchain", &cc, "static_library", &archive, "alwayslink?", &alwayslink); err != nil {
		return nil, err
	}
	if actions.Constructor() != starlark.String("actions") || config.toolchain != cc || archive.directory {
		return nil, fmt.Errorf("expected a static library file and matching toolchain")
	}
	return starlarkstruct.FromStringDict(libraryToLink, starlark.StringDict{
		"static_library": archive, "alwayslink": starlark.Bool(alwayslink),
	}), nil
}

func createLinkerInput(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var owner labelValue
	libs := &fileSet{}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "owner", &owner, "libraries??", &libs); err != nil {
		return nil, err
	}
	if libs.Truth() && libs.elementType != libraryToLink.key {
		return nil, fmt.Errorf("expected a depset of LibraryToLink")
	}
	libraries := starlark.NewList(libs.flatten())
	libraries.Freeze()
	return starlarkstruct.FromStringDict(linkerInput, starlark.StringDict{
		"owner": owner, "libraries": libraries,
	}), nil
}

func createLinkingContext(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var inputs *fileSet
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "linker_inputs", &inputs); err != nil {
		return nil, err
	}
	if inputs.Truth() && inputs.elementType != linkerInput.key {
		return nil, fmt.Errorf("expected a depset of LinkerInput")
	}
	return record("LinkingContext", starlark.StringDict{"linker_inputs": inputs}), nil
}

// Keep native nodes intact across Starlark provider edges. In particular,
// a consuming link may still choose objects instead of an unused archive.
type ccProviderValue struct {
	providerInstance
	info *ccInfo
}

func (*ccProviderValue) Type() string { return "CcInfo" }

func nativeCcInfo(info *ccInfo) *ccProviderValue {
	return &ccProviderValue{starlarkstruct.FromStringDict(ccInfoProvider, nil), info}
}

func newCcInfo(args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var compile, link *starlarkstruct.Struct
	if err := starlark.UnpackArgs("CcInfo", args, kwargs, "compilation_context??", &compile, "linking_context??", &link); err != nil {
		return nil, err
	}
	if compile != nil && compile != emptyCompilationContext {
		return nil, fmt.Errorf("unsupported compilation context")
	}
	result := &ccProviderValue{starlarkstruct.FromKeywords(ccInfoProvider, kwargs), &ccInfo{}}
	if link == nil {
		return result, nil
	}
	if link.Constructor() != starlark.String("LinkingContext") {
		return nil, fmt.Errorf("expected a linking context")
	}
	inputs, _ := link.Attr("linker_inputs")
	for _, input := range inputs.(*fileSet).flatten() {
		libraries, _ := input.(providerInstance).Attr("libraries")
		for lib := range libraries.(*starlark.List).Elements() {
			fields := lib.(providerInstance)
			file, _ := fields.Attr("static_library")
			alwayslink, _ := fields.Attr("alwayslink")
			result.info.deps = append(result.info.deps, &ccInfo{
				archive: file.(*ruleFile).name, alwayslink: bool(alwayslink.Truth()),
			})
		}
	}
	return result, nil
}

func mergeCcInfos(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var direct, transitive *starlark.List
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "cc_infos?", &transitive, "direct_cc_infos?", &direct); err != nil {
		return nil, err
	}
	result := &ccInfo{}
	for _, list := range []*starlark.List{direct, transitive} {
		if list == nil {
			continue
		}
		for item := range list.Elements() {
			value, ok := item.(*ccProviderValue)
			if !ok {
				return nil, fmt.Errorf("expected CcInfo, got %s", item.Type())
			}
			result.deps = append(result.deps, value.info)
		}
	}
	return nativeCcInfo(result), nil
}

package build

import (
	"fmt"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

var ccInfoProvider = &provider{key: "CcInfo"}
var libraryToLink = &provider{key: "LibraryToLink"}
var linkerInput = &provider{key: "LinkerInput"}

// Keep the selected objects with a LibraryToLink so a rule can rebuild a
// linking context from its inputs without forcing static archive creation.
type ccLibraryValue struct {
	*starlarkstruct.Struct
	selected *ccInfo
}

func (*ccLibraryValue) Type() string { return "LibraryToLink" }
func (l *ccLibraryValue) CompareSameType(op syntax.Token, other starlark.Value, depth int) (bool, error) {
	return l.Struct.CompareSameType(op, other.(*ccLibraryValue).Struct, depth)
}

func libraryValue(info *ccInfo, archive *ruleFile) *ccLibraryValue {
	fields := starlark.StringDict{
		"alwayslink": starlark.Bool(info.alwayslink), "static_library": starlark.None,
		"pic_static_library": starlark.None, "objects": emptyTags, "pic_objects": emptyTags,
		"dynamic_library": starlark.None, "resolved_symlink_dynamic_library": starlark.None,
		"interface_library": starlark.None, "resolved_symlink_interface_library": starlark.None,
	}
	if archive != nil {
		fields["static_library"] = archive
	} else if v := info.variants; v != nil {
		file := func(name string) *ruleFile {
			rel, _ := relativeFile(name, "")
			return &ruleFile{name: name, short: shortPath(rel), owner: info.owner}
		}
		objects := func(names []string) *starlark.List {
			files := make(starlark.Tuple, len(names))
			for i, name := range names {
				files[i] = file(name)
			}
			return starlark.NewList(files)
		}
		if info.archive != v.picArchive {
			fields["static_library"] = file(info.archive)
			fields["objects"] = objects(info.objects)
		}
		fields["pic_static_library"] = file(v.picArchive)
		fields["pic_objects"] = objects(v.picObjects)
		if v.shared != "" {
			fields["dynamic_library"] = file(v.solib)
			fields["resolved_symlink_dynamic_library"] = file(v.shared)
		}
	}
	value := starlarkstruct.FromStringDict(libraryToLink, fields)
	value.Freeze()
	return &ccLibraryValue{value, &ccInfo{archive: info.archive, objects: info.objects, alwayslink: info.alwayslink}}
}

func createLibraryToLink(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var actions *actionMethods
	var cc *starlarkstruct.Struct
	var config *featureConfiguration
	var archive *ruleFile
	var alwayslink bool
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "actions", &actions, "feature_configuration", &config,
		"cc_toolchain", &cc, "static_library", &archive, "alwayslink?", &alwayslink); err != nil {
		return nil, err
	}
	if config.toolchain != cc || archive.directory {
		return nil, fmt.Errorf("expected a static library file and matching toolchain")
	}
	return libraryValue(&ccInfo{archive: archive.name, alwayslink: alwayslink}, archive), nil
}

// An owner can contribute multiple distinct inputs. Bazel gives each
// nonempty group of link flags its own identity, so e.g. two occurrences
// of -lfoo survive a merge, but forwarding the same input twice does not.
type ccLinkerInput struct {
	*starlarkstruct.Struct
	owner labelValue
	flags stringList
}

func (*ccLinkerInput) Type() string            { return "LinkerInput" }
func (i *ccLinkerInput) Hash() (uint32, error) { return i.owner.Hash() }
func (i *ccLinkerInput) CompareSameType(op syntax.Token, other starlark.Value, depth int) (bool, error) {
	j := other.(*ccLinkerInput)
	if len(i.flags)+len(j.flags) == 0 {
		return i.Struct.CompareSameType(op, j.Struct, depth)
	}
	switch op {
	case syntax.EQL:
		return i == j, nil
	case syntax.NEQ:
		return i != j, nil
	default:
		return false, fmt.Errorf("linker inputs do not support %s", op)
	}
}

func newLinkerInput(owner labelValue, libraries *starlark.List, flags stringList, files *fileSet) *ccLinkerInput {
	additional := emptyTags
	if files != nil {
		additional = starlark.NewList(files.flatten())
	}
	fields := starlarkstruct.FromStringDict(linkerInput, starlark.StringDict{
		"owner": owner, "libraries": libraries, "user_link_flags": flags.list(), "additional_inputs": additional,
	})
	fields.Freeze()
	return &ccLinkerInput{fields, owner, flags}
}

func createLinkerInput(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var owner labelValue
	var flags starlark.Value
	libs := &fileSet{}
	var files *fileSet
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "owner", &owner, "libraries??", &libs, "user_link_flags??", &flags, "additional_inputs??", &files); err != nil {
		return nil, err
	}
	if files != nil && files.elementType != "" {
		return nil, fmt.Errorf("additional_inputs: expected a depset of files")
	}
	if libs.Truth() && libs.elementType != libraryToLink.key {
		return nil, fmt.Errorf("expected a depset of LibraryToLink")
	}
	var opts stringList
	if flags != nil {
		values, err := sequence(flags)
		if err != nil {
			return nil, fmt.Errorf("user_link_flags: %w", err)
		}
		for value := range starlark.Elements(values) {
			flag, ok := starlark.AsString(value)
			if !ok {
				return nil, fmt.Errorf("user_link_flags: expected string, got %s", value.Type())
			}
			opts = append(opts, flag)
		}
	}
	return newLinkerInput(owner, starlark.NewList(libs.flatten()), opts, files), nil
}

func createLinkingContext(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var inputs *fileSet
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "linker_inputs", &inputs); err != nil {
		return nil, err
	}
	if inputs.Truth() && inputs.elementType != linkerInput.key {
		return nil, fmt.Errorf("expected a depset of LinkerInput")
	}
	return &linkingContext{inputs: inputs}, nil
}

// Retain the native graph when a Starlark rule forwards only the linking
// context. Flattening back into archives loses object selection and flags.
type linkingContext struct {
	info   *ccInfo
	inputs *fileSet
}

func (*linkingContext) Type() string          { return "LinkingContext" }
func (*linkingContext) String() string        { return "<LinkingContext>" }
func (*linkingContext) Freeze()               {}
func (*linkingContext) Truth() starlark.Bool  { return true }
func (*linkingContext) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: LinkingContext") }
func (*linkingContext) AttrNames() []string   { return []string{"linker_inputs"} }
func (c *linkingContext) Attr(name string) (starlark.Value, error) {
	if name != "linker_inputs" {
		return nil, nil
	}
	if c.info != nil {
		return c.info.linkerInputs(), nil
	}
	return c.inputs, nil
}

// Build a shared link-order DAG only if a rule inspects linker_inputs.
// The depset implementation stores topological children reversed.
func (c *ccInfo) linkerInputs() *fileSet {
	if c.linkInputs != nil {
		return c.linkInputs
	}
	if c.forward != nil {
		return c.forward.linkerInputs()
	}
	inputs := &fileSet{order: "topological", elementType: linkerInput.key}
	for i := len(c.deps) - 1; i >= 0; i-- {
		if child := c.deps[i].linkerInputs(); child.Truth() {
			inputs.transitive = append(inputs.transitive, child)
		}
	}
	if c.owner.name != "" {
		libs := starlark.NewList(nil)
		if c.archive != "" {
			libs.Append(libraryValue(c, nil))
		}
		inputs.direct = starlark.Tuple{newLinkerInput(labelValue{c.owner}, libs, c.linkopts, c.linkFiles)}
	}
	c.linkInputs = inputs
	return inputs
}

// Keep native nodes intact across Starlark provider edges. In particular,
// a consuming link may still choose objects instead of an unused archive.
type ccProviderValue struct {
	providerInstance
	info *ccInfo
}

func (*ccProviderValue) Type() string { return "CcInfo" }

func nativeCcInfo(info *ccInfo) *ccProviderValue {
	fields := starlark.StringDict{
		"linking_context":     &linkingContext{info: info},
		"compilation_context": &compilationContext{info: info},
	}
	return &ccProviderValue{starlarkstruct.FromStringDict(ccInfoProvider, fields), info}
}

func newCcInfo(args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var compile starlark.Value
	var link *linkingContext
	if err := starlark.UnpackArgs("CcInfo", args, kwargs, "compilation_context??", &compile, "linking_context??", &link); err != nil {
		return nil, err
	}
	result := &ccInfo{}
	if compile != nil && compile != gccCompilationContext {
		ctx, ok := compile.(*compilationContext)
		if !ok {
			return nil, fmt.Errorf("expected CompilationContext, got %s", compile.Type())
		}
		result.compileFrom = ctx.info
	}
	if link == nil {
		return nativeCcInfo(result), nil
	}
	if link.info != nil {
		result.forward = link.info
		return nativeCcInfo(result), nil
	}
	result.linkInputs = link.inputs
	for _, input := range result.linkInputs.flatten() {
		item, ok := input.(*ccLinkerInput)
		if !ok {
			return nil, fmt.Errorf("expected LinkerInput, got %s", input.Type())
		}
		result.linkopts = append(result.linkopts, item.flags...)
		additional, _ := item.Attr("additional_inputs")
		for file := range additional.(*starlark.List).Elements() {
			if result.linkFiles == nil {
				result.linkFiles = &fileSet{}
			}
			result.linkFiles.direct = append(result.linkFiles.direct, file)
		}
		libraries, _ := item.Attr("libraries")
		for lib := range libraries.(*starlark.List).Elements() {
			library, ok := lib.(*ccLibraryValue)
			if !ok {
				return nil, fmt.Errorf("expected LibraryToLink, got %s", lib.Type())
			}
			result.deps = append(result.deps, library.selected)
		}
	}
	return nativeCcInfo(result), nil
}

func mergeCcInfos(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var direct, transitive *starlark.List
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "cc_infos?", &transitive, "direct_cc_infos?", &direct); err != nil {
		return nil, err
	}
	result := &ccInfo{}
	if direct != nil {
		result.directDeps = direct.Len()
	}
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

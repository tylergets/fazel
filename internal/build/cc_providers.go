package build

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

var ccInfoProvider = &provider{key: "CcInfo"}
var libraryToLink = &provider{key: "LibraryToLink"}
var linkerInput = &provider{key: "LinkerInput"}
var emptyCompilationContext = record("CompilationContext", nil)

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
	return starlarkstruct.FromStringDict(libraryToLink, starlark.StringDict{
		"static_library": archive, "alwayslink": starlark.Bool(alwayslink),
	}), nil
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

func newLinkerInput(owner labelValue, libraries *starlark.List, flags stringList) *ccLinkerInput {
	fields := starlarkstruct.FromStringDict(linkerInput, starlark.StringDict{
		"owner": owner, "libraries": libraries, "user_link_flags": flags.list(), "additional_inputs": emptyTags,
	})
	fields.Freeze()
	return &ccLinkerInput{fields, owner, flags}
}

func createLinkerInput(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var owner labelValue
	var flags starlark.Value
	libs := &fileSet{}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "owner", &owner, "libraries??", &libs, "user_link_flags??", &flags); err != nil {
		return nil, err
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
	return newLinkerInput(owner, starlark.NewList(libs.flatten()), opts), nil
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
			file := func(name string) *ruleFile {
				rel, _ := relativeFile(name, "")
				return &ruleFile{name: name, short: shortPath(rel), owner: c.owner}
			}
			fields := starlark.StringDict{
				"alwayslink": starlark.Bool(c.alwayslink), "static_library": starlark.None,
				"pic_static_library": starlark.None, "objects": emptyTags, "pic_objects": emptyTags,
			}
			prefix := ""
			if len(c.objects) > 0 && strings.HasSuffix(c.objects[0], ".pic.o") {
				prefix = "pic_"
			}
			objects := starlark.NewList(nil)
			for _, obj := range c.objects {
				objects.Append(file(obj))
			}
			fields[prefix+"objects"] = objects
			fields[prefix+"static_library"] = file(c.archive)
			libs.Append(starlarkstruct.FromStringDict(libraryToLink, fields))
		}
		inputs.direct = starlark.Tuple{newLinkerInput(labelValue{c.owner}, libs, c.linkopts)}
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
	fields := starlark.StringDict{"linking_context": &linkingContext{info: info}}
	if info.forward != nil || len(info.headers)+len(info.deps)+len(info.srcHeaders)+len(info.exportFlags) == 0 {
		fields["compilation_context"] = gccCompilationContext
	}
	return &ccProviderValue{starlarkstruct.FromStringDict(ccInfoProvider, fields), info}
}

func newCcInfo(args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var compile *starlarkstruct.Struct
	var link *linkingContext
	if err := starlark.UnpackArgs("CcInfo", args, kwargs, "compilation_context??", &compile, "linking_context??", &link); err != nil {
		return nil, err
	}
	if compile != nil && compile != emptyCompilationContext && compile != gccCompilationContext {
		return nil, fmt.Errorf("unsupported compilation context")
	}
	if link == nil {
		return nativeCcInfo(&ccInfo{}), nil
	}
	if link.info != nil {
		return nativeCcInfo(&ccInfo{forward: link.info}), nil
	}
	result := &ccInfo{linkInputs: link.inputs}
	for _, input := range result.linkInputs.flatten() {
		item, ok := input.(*ccLinkerInput)
		if !ok {
			return nil, fmt.Errorf("expected LinkerInput, got %s", input.Type())
		}
		result.linkopts = append(result.linkopts, item.flags...)
		libraries, _ := item.Attr("libraries")
		for lib := range libraries.(*starlark.List).Elements() {
			fields := lib.(providerInstance)
			file, _ := fields.Attr("static_library")
			if file == starlark.None {
				file, _ = fields.Attr("pic_static_library")
			}
			alwayslink, _ := fields.Attr("alwayslink")
			result.deps = append(result.deps, &ccInfo{
				archive: file.(*ruleFile).name, alwayslink: bool(alwayslink.Truth()),
			})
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

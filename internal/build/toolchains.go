package build

import (
	"fmt"
	"os"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var templateVariableInfo = &provider{key: "TemplateVariableInfo"}
var constraintValueInfo = &provider{key: "ConstraintValueInfo"}

// rules_cc constructs an empty compilation context at module load, even
// when the consumer only imports a non-C++ toolchain.
var ccCommon = record("cc_common", starlark.StringDict{
	"merge_cc_infos":                        starlark.NewBuiltin("merge_cc_infos", unsupportedBuiltin),
	"do_not_use_tools_cpp_compiler_present": starlark.NewBuiltin("do_not_use_tools_cpp_compiler_present", unsupportedBuiltin),
	"internal_DO_NOT_USE": constantBuiltin("internal_DO_NOT_USE", record("cc_internal", starlark.StringDict{
		"create_header_info": constantBuiltin("create_header_info", record("header_info", nil)),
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
	"ConstraintValueInfo":  constraintValueInfo,
	"TemplateVariableInfo": templateVariableInfo,
	"ToolchainInfo": starlark.NewBuiltin("ToolchainInfo", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) != 0 {
			return nil, fmt.Errorf("ToolchainInfo requires named fields")
		}
		return starlarkstruct.FromKeywords(starlark.String("ToolchainInfo"), kwargs), nil
	}),
})

// The toolchains attribute names provider targets in the current configuration,
// unlike tools, whose executable dependencies transition to the exec platform.
func (a *analyzer) templateVariables(pkg string, deps stringList) (map[string]string, error) {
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
		info := t.providers[templateVariableInfo.key]
		if info == nil {
			return nil, fmt.Errorf("%s does not provide TemplateVariableInfo", l)
		}
		dict, _ := info.(*starlarkstruct.Struct).Attr("variables")
		for _, pair := range dict.(*starlark.Dict).Items() {
			name, _ := starlark.AsString(pair[0])
			if _, set := vars[name]; !set { // Bazel uses the first matching provider.
				vars[name], _ = starlark.AsString(pair[1])
			}
		}
	}
	return vars, nil
}

var configCommon = record("config_common", starlark.StringDict{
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

var noToolchains = func() *starlark.Dict {
	empty := starlark.NewDict(0)
	empty.Freeze()
	return empty
}()

func (a *analyzer) resolveToolchains(pkg string, types toolchainRequirements) (*starlark.Dict, error) {
	if len(types) == 0 {
		return noToolchains, nil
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
		value, err := a.toolchain(r, want)
		if err != nil {
			return nil, err
		}
		if value == nil {
			if req.mandatory {
				return nil, fmt.Errorf("no compatible registered toolchain for %s", want)
			}
			value = starlark.None
		}
		if err := result.SetKey(req.name, value); err != nil {
			return nil, err
		}
		if err := result.SetKey(labelValue{want}, value); err != nil {
			return nil, err
		}
	}
	result.Freeze()
	return result, nil
}

// Registration order breaks ties among toolchains compatible with the
// current Linux x86-64 execution and target platforms.
func (a *analyzer) toolchain(r *resolver, want label) (starlark.Value, error) {
	if selected := a.selected[want]; selected != nil {
		return selected, nil
	}
	for _, text := range r.toolchains {
		l, err := a.parseLabel("", text)
		if err != nil {
			return nil, err
		}
		f, err := a.load(l.pkg)
		if err != nil {
			return nil, err
		}
		rule := f.rules[l.name]
		if rule == nil || rule.kind != "toolchain" {
			return nil, fmt.Errorf("%s is not a registered toolchain target", text)
		}
		typ, err := a.parseLabel(l.pkg, rule.toolchainType)
		if err != nil {
			return nil, err
		}
		if typ != want || !compatible(rule.execConstraints) || !compatible(rule.targetConstraints) {
			continue
		}
		t, err := a.resolve(l, l.pkg)
		if err != nil {
			return nil, err
		}
		if t.toolchain == nil {
			return nil, fmt.Errorf("%s does not provide ToolchainInfo", text)
		}
		if a.selected == nil {
			a.selected = make(map[label]starlark.Value)
		}
		a.selected[want] = t.toolchain
		return t.toolchain, nil
	}
	if want == (label{"external/bazel_tools/tools/sh", "toolchain_type"}) {
		return record("ToolchainInfo", starlark.StringDict{"path": starlark.String(os.Getenv("FAZEL_SCRIPT_SHELL"))}), nil
	}
	return nil, nil
}

func compatible(constraints []string) bool {
	for _, c := range constraints {
		if !platformMatches(c) {
			return false
		}
	}
	return true
}

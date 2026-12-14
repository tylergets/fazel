package build

import (
	"fmt"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var platformCommon = record("platform_common", starlark.StringDict{
	"ToolchainInfo": starlark.NewBuiltin("ToolchainInfo", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) != 0 {
			return nil, fmt.Errorf("ToolchainInfo requires named fields")
		}
		return starlarkstruct.FromKeywords(starlark.String("ToolchainInfo"), kwargs), nil
	}),
})

func (a *analyzer) resolveToolchains(pkg string, types []string) (*starlark.Dict, error) {
	result := starlark.NewDict(len(types))
	for _, text := range types {
		r, err := a.resolver()
		if err != nil {
			return nil, err
		}
		want, err := a.parseLabel(pkg, text)
		if err != nil {
			return nil, err
		}
		value, err := a.toolchain(r, want)
		if err != nil {
			return nil, err
		}
		if err := result.SetKey(starlark.String(text), value); err != nil {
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
	return nil, fmt.Errorf("no compatible registered toolchain for %s", want)
}

func compatible(constraints []string) bool {
	for _, c := range constraints {
		if !platformMatches(c) {
			return false
		}
	}
	return true
}

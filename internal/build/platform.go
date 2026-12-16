package build

import (
	"fmt"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

type platformAttrs struct {
	values, parents labelList
}

var (
	constraintSettingInfo = &provider{key: "ConstraintSettingInfo"}
	constraintValueInfo   = &provider{key: "ConstraintValueInfo"}
	platformInfo          = &provider{key: "PlatformInfo"}
	hostPlatform          = label{"external/bazel_tools/tools", "host_platform"}
	cpuConstraint         = label{"external/platforms/cpu", "cpu"}
	osConstraint          = label{"external/platforms/os", "os"}
)

// These native providers expose no labels. In Bazel 7 the serialization
// methods appear in dir(), but only data fields go into the encoding.
type platformFields struct {
	legacy     bool
	hasDefault starlark.Value // nil except on ConstraintSettingInfo
}

func (a *analyzer) platformFields() platformFields {
	return platformFields{legacy: !strings.HasPrefix(a.bazelVersion, "9.")}
}

func (f platformFields) AttrNames() []string {
	var names []string
	if f.hasDefault != nil {
		names = append(names, "has_default_constraint_value")
	}
	if f.legacy {
		names = append(names, "to_json", "to_proto")
	}
	return names
}

func (f platformFields) MarshalJSON() ([]byte, error) {
	if f.hasDefault == nil {
		return []byte("{}"), nil
	}
	return fmt.Appendf(nil, `{"has_default_constraint_value":%t}`, f.hasDefault), nil
}

func (f platformFields) Attr(name string) (starlark.Value, error) {
	if name == "has_default_constraint_value" {
		return f.hasDefault, nil
	}
	if !f.legacy || name != "to_json" && name != "to_proto" {
		return nil, nil
	}
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if err := starlark.UnpackArgs(name, args, kwargs); err != nil {
			return nil, err
		}
		if name == "to_json" {
			data, err := f.MarshalJSON()
			return starlark.String(data), err
		}
		if f.hasDefault == nil {
			return starlark.String(""), nil
		}
		return starlark.String(fmt.Sprintf("has_default_constraint_value: %t\n", f.hasDefault)), nil
	}), nil
}

type platformValue struct {
	platformFields
	name        label
	constraints string
}

func (platformValue) Constructor() starlark.Value { return platformInfo }
func (platformValue) Type() string                { return platformInfo.key }
func (platformValue) Freeze()                     {}
func (platformValue) Truth() starlark.Bool        { return true }
func (p platformValue) Hash() (uint32, error)     { return labelValue{p.name}.Hash() }
func (p platformValue) String() string {
	return "PlatformInfo(" + p.name.settingKey() + ", constraints=" + p.constraints + ")"
}

// Native constraint providers are opaque, hashable values. Keep the resolved
// setting with the value so ctx queries don't need to load its package again.
type constraintInfo struct {
	platformFields
	setting, defaultValue, value label
}

func (c constraintInfo) Constructor() starlark.Value {
	if c.value.name == "" {
		return constraintSettingInfo
	}
	return constraintValueInfo
}
func (c constraintInfo) Type() string       { return c.Constructor().(*provider).key }
func (constraintInfo) Freeze()              {}
func (constraintInfo) Truth() starlark.Bool { return true }
func (c constraintInfo) Hash() (uint32, error) {
	if c.value.name != "" {
		return labelValue{c.value}.Hash()
	}
	return labelValue{c.setting}.Hash()
}
func (c constraintInfo) String() string {
	setting := c.setting.settingKey()
	if c.value.name != "" {
		return "ConstraintValueInfo(setting=" + setting + ", " + c.value.settingKey() + ")"
	}
	if c.defaultValue.name != "" {
		setting += ", default_constraint_value=" + c.defaultValue.settingKey()
	}
	return "ConstraintSettingInfo(" + setting + ")"
}

func (a *analyzer) matchesConstraint(c constraintInfo) bool {
	setting, value := constraintLabel(c.setting), constraintLabel(c.value)
	if a.platform == nil && (setting == cpuConstraint || setting == osConstraint) {
		return hostHas(value)
	}
	if selected, ok := a.platform[setting]; ok {
		return selected == value
	}
	return constraintLabel(c.defaultValue) == value
}

// During select evaluation the declaring package can still be in progress.
// Follow aliases using its current rules and defer forward references.
func (p *loader) constraintValue(value label, rule *rule) (constraintInfo, error) {
	setting, err := p.a.parseLabel(value.pkg, rule.actual)
	var seen []label
	for err == nil {
		rules := p.rules
		if setting.pkg != p.pkg || rules == nil {
			f, err := p.a.load(setting.pkg)
			if err != nil {
				return constraintInfo{}, err
			}
			rules = f.rules
		}
		def := rules[setting.name]
		if def == nil {
			return constraintInfo{}, fmt.Errorf("%w %s", errForwardCondition, setting)
		}
		if def.kind == "constraint_setting" {
			info, err := p.a.constraintSetting(setting, def)
			info.value = value
			return info, err
		}
		if def.kind != "alias" {
			return constraintInfo{}, fmt.Errorf("%s is not a constraint setting", setting)
		}
		if slices.Contains(seen, setting) {
			return constraintInfo{}, fmt.Errorf("alias cycle at %s", setting)
		}
		seen = append(seen, setting)
		setting, err = p.a.parseLabel(setting.pkg, def.actual)
	}
	return constraintInfo{}, err
}

func (a *analyzer) constraintSetting(setting label, def *rule) (constraintInfo, error) {
	info := constraintInfo{platformFields: a.platformFields(), setting: setting}
	var err error
	if def.actual != "" {
		// The default is a label, not a dependency. Bazel preserves even
		// an alias here instead of following it to the underlying value.
		info.defaultValue, err = a.parseLabelMode(setting.pkg, def.actual, true)
	}
	return info, err
}

// The native option accepts a string flag, but a transition reading it
// receives a list of Labels. Keep the actual platform name (even for an
// alias of the host) for the configuration fingerprint.
func (a *analyzer) platformOption(v starlark.Value) (starlark.Value, error) {
	if list, ok := v.(*starlark.List); ok {
		if list.Len() == 0 {
			return a.settingDefault(platformsOption)
		}
		if list.Len() != 1 {
			return nil, fmt.Errorf("expected one target platform, got %s", v)
		}
		v = list.Index(0)
	}
	l, ok := v.(labelValue)
	if !ok {
		text, ok := starlark.AsString(v)
		if !ok || !strings.Contains(text, "//") {
			return nil, fmt.Errorf("expected an absolute platform label, got %s", v)
		}
		var err error
		l.label, err = a.parseLabelMode("", text, true)
		if err != nil {
			return nil, err
		}
	}
	return starlark.NewList([]starlark.Value{l}), nil
}

// Normalize the version-dependent canonical name only for constraint
// comparisons. Keep other labels scoped to their declaring repository.
func constraintLabel(l label) label {
	if repo, pkg := splitRepository(l.pkg); repo == "platforms~" || repo == "platforms+" {
		l.pkg = "external/platforms/" + pkg
	}
	return l
}

// PlatformInfo renders each level's own constraints in declaration order,
// including values overridden by a child. Transitions need only the map.
type platformLevels [][]label

func (levels platformLevels) String() string {
	var b strings.Builder
	for i := range levels {
		b.WriteByte('<')
		if i+1 < len(levels) {
			b.WriteString("parent: ")
		}
	}
	for i := len(levels) - 1; i >= 0; i-- {
		b.WriteByte('[')
		for j, value := range levels[i] {
			if j > 0 {
				b.WriteString(", ")
			}
			b.WriteString(value.settingKey())
		}
		b.WriteString("]>")
		if i > 0 {
			b.WriteString(", ")
		}
	}
	return b.String()
}

func (a *analyzer) platformConstraints(l label, seen map[label]bool, levels *platformLevels) (map[label]label, error) {
	if seen[l] {
		return nil, fmt.Errorf("platform cycle at %s", l)
	}
	seen[l] = true
	if l == hostPlatform || constraintLabel(l) == (label{"external/platforms/host", "host"}) {
		values := map[label]label{
			cpuConstraint: {cpuConstraint.pkg, "x86_64"},
			osConstraint:  {osConstraint.pkg, "linux"},
		}
		if levels != nil {
			*levels = append(*levels, []label{values[cpuConstraint], values[osConstraint]})
		}
		return values, nil
	}
	f, err := a.load(l.pkg)
	if err != nil {
		return nil, err
	}
	r := f.rules[l.name]
	if r != nil && r.kind == "alias" {
		actual, err := a.parseLabel(l.pkg, r.actual)
		if err != nil {
			return nil, err
		}
		return a.platformConstraints(actual, seen, levels)
	}
	if r == nil || r.platform == nil {
		return nil, fmt.Errorf("%s is not a platform", l)
	}
	if r.selectErr != nil {
		return nil, r.selectErr
	}
	var direct []label
	if levels != nil {
		direct = make([]label, len(r.platform.values))
		*levels = append(*levels, direct)
	}
	values := make(map[label]label)
	for i, text := range r.platform.values {
		value, err := a.parseLabel(l.pkg, text)
		if err != nil {
			return nil, err
		}
		value, err = a.followAliases(value)
		if err != nil {
			return nil, err
		}
		file, err := a.load(value.pkg)
		if err != nil {
			return nil, err
		}
		rule := file.rules[value.name]
		if rule == nil || rule.kind != "constraint_value" {
			return nil, fmt.Errorf("%s is not a constraint value", value)
		}
		p := loader{a: a, pkg: value.pkg, rules: file.rules}
		info, err := p.constraintValue(value, rule)
		if err != nil {
			return nil, err
		}
		setting := constraintLabel(info.setting)
		if prev, ok := values[setting]; ok {
			return nil, fmt.Errorf("%s: conflicting constraints %s and %s", l, prev, value)
		}
		values[setting] = constraintLabel(value)
		if levels != nil {
			direct[i] = value
		}
	}
	if len(r.platform.parents) > 1 {
		return nil, fmt.Errorf("%s: expected at most one platform parent", l)
	}
	for _, text := range r.platform.parents {
		parent, err := a.parseLabelMode(l.pkg, text, true)
		if err != nil {
			return nil, err
		}
		inherited, err := a.platformConstraints(parent, seen, levels)
		if err != nil {
			return nil, err
		}
		for setting, value := range inherited {
			if _, ok := values[setting]; !ok {
				values[setting] = value
			}
		}
	}
	return values, nil
}

func (a *analyzer) targetMatches(pkg, text string) bool {
	if a.platform == nil && strings.HasPrefix(text, "@platforms//") {
		return platformMatches(text)
	}
	l, err := a.parseLabelMode(pkg, text, true)
	return err == nil && a.targetHas(l)
}

func hostHas(l label) bool {
	return l == (label{cpuConstraint.pkg, "x86_64"}) || l == (label{osConstraint.pkg, "linux"})
}

// After following an alias, the canonical label may not have an apparent
// name in the consumer's repository. Compare it without mapping it again.
func (a *analyzer) targetHas(l label) bool {
	l = constraintLabel(l)
	if a.platform == nil {
		return hostHas(l)
	}
	for _, value := range a.platform {
		if value == l {
			return true
		}
	}
	return false
}

func (a *analyzer) targetCompatible(pkg string, constraints []string) bool {
	for _, text := range constraints {
		if !a.targetMatches(pkg, text) {
			return false
		}
	}
	return true
}

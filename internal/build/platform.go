package build

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
)

type platformAttrs struct {
	values, parents labelList
}

var (
	platformInfo  = &provider{key: "PlatformInfo"}
	hostPlatform  = label{"external/bazel_tools/tools", "host_platform"}
	cpuConstraint = label{"external/platforms/cpu", "cpu"}
	osConstraint  = label{"external/platforms/os", "os"}
)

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

func (a *analyzer) platformConstraints(l label, seen map[label]bool) (map[label]label, error) {
	if seen[l] {
		return nil, fmt.Errorf("platform cycle at %s", l)
	}
	seen[l] = true
	if l == hostPlatform || constraintLabel(l) == (label{"external/platforms/host", "host"}) {
		return map[label]label{
			cpuConstraint: {cpuConstraint.pkg, "x86_64"},
			osConstraint:  {osConstraint.pkg, "linux"},
		}, nil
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
		return a.platformConstraints(actual, seen)
	}
	if r == nil || r.platform == nil {
		return nil, fmt.Errorf("%s is not a platform", l)
	}
	if r.selectErr != nil {
		return nil, r.selectErr
	}
	values := make(map[label]label)
	for _, text := range r.platform.values {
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
		setting, err := a.parseLabelMode(value.pkg, rule.actual, true)
		if err != nil {
			return nil, err
		}
		setting = constraintLabel(setting)
		if prev, ok := values[setting]; ok {
			return nil, fmt.Errorf("%s: conflicting constraints %s and %s", l, prev, value)
		}
		values[setting] = constraintLabel(value)
	}
	if len(r.platform.parents) > 1 {
		return nil, fmt.Errorf("%s: expected at most one platform parent", l)
	}
	for _, text := range r.platform.parents {
		parent, err := a.parseLabelMode(l.pkg, text, true)
		if err != nil {
			return nil, err
		}
		inherited, err := a.platformConstraints(parent, seen)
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

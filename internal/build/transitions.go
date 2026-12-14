package build

import (
	"encoding/binary"
	"fmt"
	"maps"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

const (
	cpuOption     = "//command_line_option:cpu"
	testArgOption = "//command_line_option:test_arg"
)

var config = func() starlark.Value {
	fields := starlark.StringDict{}
	for _, kind := range []string{"string", "int", "bool", "string_list"} {
		fields[kind] = starlark.NewBuiltin(kind, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var flag bool
			if err := starlark.UnpackArgs("config."+kind, args, kwargs, "flag?", &flag); err != nil {
				return nil, err
			}
			return &settingType{record("build_setting", nil), kind}, nil
		})
	}
	return record("config", fields)
}()

type settingType struct {
	*starlarkstruct.Struct
	kind string
}

func settingKind(v starlark.Value) string {
	if _, ok := v.(*starlark.List); ok {
		var list stringList
		if list.Unpack(v) == nil {
			return "string_list"
		}
	}
	return v.Type()
}

type transition struct {
	*starlarkstruct.Struct
	impl            starlark.Callable
	inputs, outputs stringList
}

func defineTransition(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	t := &transition{Struct: record("transition", nil)}
	if err := starlark.UnpackArgs("transition", args, kwargs, "implementation", &t.impl, "inputs", &t.inputs, "outputs", &t.outputs); err != nil {
		return nil, err
	}
	for _, keys := range []stringList{t.inputs, t.outputs} {
		seen := map[string]bool{}
		for _, key := range keys {
			if !strings.HasPrefix(key, "//") || seen[key] {
				return nil, fmt.Errorf("invalid or duplicate transition key %q", key)
			}
			seen[key] = true
		}
	}
	return t, nil
}

func (a *analyzer) cpu() string {
	if v, ok := starlark.AsString(a.settings[cpuOption]); ok {
		return v
	}
	return "k8"
}

func (a *analyzer) settingDefault(key string) (starlark.Value, error) {
	switch key {
	case cpuOption:
		return starlark.String("k8"), nil
	case testArgOption:
		return starlark.NewList(nil), nil
	}
	l, err := parseLabel("", key)
	if err != nil || l.String() != key || l.pkg == "command_line_option" {
		return nil, fmt.Errorf("unsupported transition option %q", key)
	}
	f, err := a.load(l.pkg)
	if err != nil {
		return nil, err
	}
	return buildSetting(l, f.rules[l.name])
}

func buildSetting(l label, r *rule) (starlark.Value, error) {
	if r == nil || r.custom == nil || r.custom.setting == nil {
		return nil, fmt.Errorf("%s is not a build setting", l)
	}
	return r.custom.setting, nil
}

func (p *loader) flagValue(key string) (starlark.Value, error) {
	l, err := p.a.parseLabel(p.pkg, key)
	if err != nil {
		return nil, err
	}
	if v := p.a.settings[l.String()]; v != nil {
		return v, nil
	}
	if l.pkg != p.pkg {
		return p.a.settingDefault(l.String())
	}
	r := p.rules[l.name]
	if r == nil {
		return nil, errForwardCondition
	}
	return buildSetting(l, r)
}

type branch struct {
	key starlark.Value
	cfg *analyzer
}

func (a *analyzer) transition(t *transition, attrs starlark.StringDict, incoming bool) ([]branch, error) {
	if a == a.exec {
		return nil, fmt.Errorf("custom transitions in the exec configuration are unsupported")
	}
	settings := starlark.NewDict(len(t.inputs))
	for _, key := range t.inputs {
		v := a.settings[key]
		if v == nil {
			var err error
			v, err = a.settingDefault(key)
			if err != nil {
				return nil, err
			}
		}
		settings.SetKey(starlark.String(key), v)
	}
	settings.Freeze()
	attr := record("attr", attrs)
	attr.Freeze()
	result, err := starlark.Call(&starlark.Thread{Name: t.impl.Name()}, t.impl, starlark.Tuple{settings, attr}, nil)
	if err != nil {
		return nil, fmt.Errorf("transition %s: %w", t.impl.Name(), err)
	}
	d, ok := result.(*starlark.Dict)
	if !ok {
		return nil, fmt.Errorf("transition %s must return a dictionary", t.impl.Name())
	}
	items := d.Items()
	if len(items) == 0 {
		return []branch{{starlark.None, a}}, nil
	}
	if _, split := items[0][1].(*starlark.Dict); !split {
		items = []starlark.Tuple{{starlark.None, d}}
	} else if incoming {
		return nil, fmt.Errorf("a rule transition cannot split")
	}
	var branches []branch
	for _, item := range items {
		changes, ok := item[1].(*starlark.Dict)
		if !ok || item[0] != starlark.None && item[0].Type() != "string" || changes.Len() != len(t.outputs) {
			return nil, fmt.Errorf("expected transition outputs %v, got %s", t.outputs, item[1])
		}
		next := maps.Clone(a.settings)
		if next == nil {
			next = starlark.StringDict{}
		}
		for _, key := range t.outputs {
			value, found, _ := changes.Get(starlark.String(key))
			if !found {
				return nil, fmt.Errorf("missing transition output %s", key)
			}
			def, err := a.settingDefault(key)
			if err != nil {
				return nil, err
			}
			if settingKind(value) != settingKind(def) {
				return nil, fmt.Errorf("%s: expected %s, got %s", key, settingKind(def), value)
			}
			if key == cpuOption && !validRepo(string(value.(starlark.String))) {
				return nil, fmt.Errorf("invalid cpu %s", value)
			}
			if equal, _ := starlark.Equal(value, def); equal {
				delete(next, key)
			} else {
				value.Freeze()
				next[key] = value
			}
		}
		branches = append(branches, branch{item[0], a.configured(next)})
	}
	return branches, nil
}

// OutputPathMnemonicComputer fingerprints sorted, length-prefixed changes
// from the baseline. CPU is already encoded in the directory name.
func settingText(v starlark.Value) string {
	switch val := v.(type) {
	case starlark.String:
		return string(val)
	case starlark.Bool:
		return strings.ToLower(val.String())
	case *starlark.List:
		var list stringList
		list.Unpack(val)
		return "[" + strings.Join(list, ", ") + "]"
	}
	return v.String()
}

func (a *analyzer) configured(settings starlark.StringDict) *analyzer {
	if a.configs == nil {
		a.configs = map[string]*analyzer{a.binPrefix(): a}
	}
	cpu := "k8"
	var encoded []byte
	for _, key := range settings.Keys() {
		if key == cpuOption {
			cpu = settingText(settings[key])
			continue
		}
		option := key + "=" + settingText(settings[key])
		encoded = binary.AppendUvarint(encoded, uint64(len(option)))
		encoded = append(encoded, option...)
	}
	dir := "bazel-out/" + cpu + "-" + a.opts.Mode
	if len(encoded) > 0 {
		dir += "-ST-" + cache.Digest(encoded)[:12]
	}
	prefix := dir + "/bin/"
	if cfg := a.configs[prefix]; cfg != nil {
		return cfg
	}
	cfg := newAnalyzer(a.analysisState, a.opts)
	cfg.settings, cfg.prefix = settings, prefix
	a.configs[prefix] = cfg
	return cfg
}

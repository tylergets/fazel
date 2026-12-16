package build

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

const (
	cpuOption            = "//command_line_option:cpu"
	modeOption           = "//command_line_option:compilation_mode"
	hostCPUOption        = "//command_line_option:host_cpu"
	hostPlatformOption   = "//command_line_option:host_platform"
	extraPlatformsOption = "//command_line_option:extra_execution_platforms"
	extraToolsOption     = "//command_line_option:extra_toolchains"
	runfileLinksOption   = "//command_line_option:build_runfile_links"
	runfilesOption       = "//command_line_option:enable_runfiles"
	stampOption          = "//command_line_option:stamp"
	coverageOption       = "//command_line_option:collect_code_coverage"
	suffixOption         = "//command_line_option:platform_suffix"
	platformsOption      = "//command_line_option:platforms"
	testArgOption        = "//command_line_option:test_arg"
	allowFailuresOption  = "//command_line_option:allow_analysis_failures"
)

var noneTransition = &transition{Struct: record("none_transition", nil)}

// Bazel exposes --enable_runfiles=auto as an opaque TriState to Starlark.
// A pass-through transition can return it without forcing a different mode.
type autoRunfiles struct{}

func (autoRunfiles) Type() string { return "TriState" }
func (autoRunfiles) String() string {
	return "<unknown object com.google.devtools.common.options.TriState>"
}
func (autoRunfiles) Freeze()               {}
func (autoRunfiles) Truth() starlark.Bool  { return true }
func (autoRunfiles) Hash() (uint32, error) { return 0, nil }

// config.none() drops command-line settings, including the execution
// configuration. All callers share one configured instance of each label.
func (a *analyzer) noConfig() *analyzer {
	if a.none == nil {
		a.none = newAnalyzer(a.analysisState, Options{Mode: "fastbuild", Command: "build"})
		a.none.prefix = "bazel-out/fastbuild-noconfig/bin/"
		a.none.platform = map[label]label{}
	}
	return a.none
}

// Analysis test settings are constant, single-branch changes. Apply them
// through the same configuration cache and validation as Starlark transitions.
func analysisTestTransition(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var settings *starlark.Dict
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "settings", &settings); err != nil {
		return nil, err
	}
	t := &transition{Struct: record(fn.Name(), starlark.StringDict{"settings": settings})}
	t.pkg, _ = thread.Local("package").(string)
	for _, key := range settings.Keys() {
		text, ok := starlark.AsString(key)
		if !ok {
			return nil, fmt.Errorf("expected string analysis test setting, got %s", key.Type())
		}
		t.outputs = append(t.outputs, text)
	}
	return t, nil
}

var config = func() starlark.Value {
	fields := starlark.StringDict{}
	fields["none"] = constantBuiltin("none", noneTransition)
	fields["exec"] = starlark.NewBuiltin("exec", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var group string
		if err := starlark.UnpackArgs("config.exec", args, kwargs, "exec_group??", &group); err != nil {
			return nil, err
		}
		if group == "" {
			return starlark.String("exec"), nil
		}
		return record("exec_transition", starlark.StringDict{"group": starlark.String(group)}), nil
	})
	for _, kind := range []string{"string", "int", "bool", "string_list"} {
		fields[kind] = starlark.NewBuiltin(kind, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var flag, repeatable bool
			params := []any{"flag?", &flag}
			if kind == "string_list" {
				params = append(params, "repeatable?", &repeatable)
			}
			if err := starlark.UnpackArgs("config."+kind, args, kwargs, params...); err != nil {
				return nil, err
			}
			if repeatable && !flag {
				return nil, fmt.Errorf("repeatable string_list requires flag=True")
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
	pkg             string
}

func defineTransition(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	t := &transition{Struct: record("transition", nil)}
	t.pkg, _ = thread.Local("package").(string)
	if err := starlark.UnpackArgs("transition", args, kwargs, "implementation", &t.impl, "inputs", &t.inputs, "outputs", &t.outputs); err != nil {
		return nil, err
	}
	for _, keys := range []stringList{t.inputs, t.outputs} {
		seen := map[string]bool{}
		for _, key := range keys {
			// rules_python constructs keys with str(Label(...)), yielding
			// canonical @@repo//pkg:flag (or @@//pkg:flag in the root).
			prefix, _, absolute := strings.Cut(key, "//")
			valid := prefix == ""
			if repo, canonical := strings.CutPrefix(prefix, "@@"); canonical {
				valid = repo == "" || validPath(repo) && !strings.ContainsAny(repo, "/@")
			} else if repo, apparent := strings.CutPrefix(prefix, "@"); apparent {
				valid = repo == "" || validRepo(repo)
			}
			if !absolute || !valid || seen[key] {
				return nil, fmt.Errorf("invalid or duplicate transition key %q", key)
			}
			seen[key] = true
		}
	}
	return t, nil
}

// The configuration fingerprint uses canonical repository names, never
// apparent aliases or execroot paths. Only the main repo omits its @@.
func (l label) settingKey() string {
	if repo, _ := splitRepository(l.pkg); repo != "" {
		return labelValue{l}.String()
	}
	return l.String()
}

// Keep apparent keys in the Starlark dictionary but resolve settings in
// the declaring .bzl's mapping only when its transition is actually used.
func (a *analyzer) transitionKey(t *transition, key string) (string, error) {
	if strings.HasPrefix(key, "//command_line_option:") {
		return key, nil
	}
	l, err := a.parseLabel(t.pkg, key)
	return l.settingKey(), err
}

func (a *analyzer) cpu() string {
	if a == a.none {
		return ""
	}
	if v, ok := starlark.AsString(a.settings[cpuOption]); ok {
		return v
	}
	return "k8"
}

// On Bazel 9 the Make variable reports the platform CPU, while --cpu
// and the output directory still use the legacy k8 spelling.
func (a *analyzer) targetCPU() string {
	if a != a.none && strings.HasPrefix(a.bazelVersion, "9.") {
		if a.platform != nil {
			if value, ok := a.platform[cpuConstraint]; ok {
				return value.name
			}
		}
		return "x86_64"
	}
	return a.cpu()
}

func (a *analyzer) defaultPlatform() labelValue {
	if !a.isExec() {
		return labelValue{hostPlatform}
	}
	if a.graph.ExecPrefix == legacyExec {
		return labelValue{label{"external/internal_platforms_do_not_use/host", "host"}}
	}
	return labelValue{label{"external/platforms/host", "host"}}
}

func (a *analyzer) settingDefault(key string) (starlark.Value, error) {
	switch key {
	case cpuOption, hostCPUOption:
		return starlark.String("k8"), nil
	case modeOption:
		if a.isExec() {
			return starlark.String("opt"), nil
		}
		return starlark.String(a.base.opts.Mode), nil
	case hostPlatformOption:
		return labelValue{hostPlatform}, nil
	case suffixOption:
		if a.isExec() {
			return starlark.String("exec"), nil
		}
		return starlark.None, nil
	case platformsOption:
		return starlark.NewList([]starlark.Value{a.defaultPlatform()}), nil
	case testArgOption, extraPlatformsOption, extraToolsOption:
		return starlark.NewList(nil), nil
	case runfileLinksOption:
		return starlark.True, nil
	case runfilesOption:
		return autoRunfiles{}, nil
	case stampOption, coverageOption, allowFailuresOption:
		return starlark.False, nil
	}
	l, err := a.parseLabelMode("", key, true)
	if err != nil || l.settingKey() != key || l.pkg == "command_line_option" {
		return nil, fmt.Errorf("unsupported transition option %q", key)
	}
	f, err := a.load(l.pkg)
	if err != nil {
		return nil, err
	}
	return a.buildSetting(l, f.rules[l.name])
}

var errFeatureFlag = errors.New("unsupported feature flag")
var errPendingFlag = errors.New("feature flag requires a configured target")

func (a *analyzer) buildSetting(l label, r *rule) (starlark.Value, error) {
	if r != nil && r.labelDefault != nil {
		target, err := a.parseLabelMode(l.pkg, string(*r.labelDefault), true)
		return labelValue{target}, err
	}
	if r != nil && r.custom != nil && r.custom.setting == nil {
		return nil, fmt.Errorf("%w %s", errFeatureFlag, l)
	}
	if r == nil || r.custom == nil || r.custom.setting == nil {
		return nil, fmt.Errorf("%s is not a build setting", l)
	}
	return r.custom.setting, nil
}

type featureFlag struct {
	allowed stringList
	value   starlark.Value
}

func (f *featureFlag) validate() error {
	slices.Sort(f.allowed)
	if len(slices.Compact(f.allowed)) != len(f.allowed) {
		return fmt.Errorf("allowed_values cannot contain duplicates")
	}
	if f.value == nil {
		return fmt.Errorf("feature flag has no default value")
	}
	if value, ok := starlark.AsString(f.value); !ok || !slices.Contains(f.allowed, value) {
		return fmt.Errorf("default_value must be one of %v", f.allowed)
	}
	return nil
}

func (p *loader) flagValue(match flagMatch) (starlark.Value, error) {
	l, err := p.a.parseLabel(p.pkg, match.key)
	if err != nil {
		return nil, err
	}
	rules := p.rules
	if l.pkg != p.pkg {
		f, err := p.a.load(l.pkg)
		if err != nil {
			return nil, err
		}
		rules = f.rules
	}
	r := rules[l.name]
	if r == nil {
		return nil, errForwardCondition
	}
	if v := p.a.settings[l.settingKey()]; r.custom == nil && v != nil {
		return v, nil
	}
	if r.flag != nil {
		if r.selectErr != nil {
			return nil, r.selectErr
		}
		if !slices.Contains(r.flag.allowed, match.value) {
			return nil, fmt.Errorf("%s: %q is not one of %v", l, match.value, r.flag.allowed)
		}
		return r.flag.value, nil
	}
	// A build setting may also export FeatureFlagInfo. config_setting
	// matches the provider's effective value, even when a transition sets
	// the underlying option. The implementation still sees the raw value.
	if r.custom != nil {
		if !p.configured {
			return nil, errPendingFlag
		}
		flag, err := p.a.resolve(l, p.pkg)
		if err != nil {
			return nil, err
		}
		if info, ok := flag.providers[featureFlagInfo.key].(starlark.HasAttrs); ok {
			return info.Attr("value")
		}
	}
	if v := p.a.settings[l.settingKey()]; v != nil {
		return v, nil
	}
	return p.a.buildSetting(l, r)
}

type branch struct {
	key   starlark.Value
	cfg   *analyzer
	order int // transition declaration order, before sorting configured dependencies
}

func (a *analyzer) transition(t *transition, attrs starlark.StringDict, incoming bool) ([]branch, error) {
	if t.impl == nil {
		settings, err := t.Attr("settings")
		if err != nil {
			return nil, err
		}
		return a.transitionBranches(t, settings.(*starlark.Dict), incoming)
	}
	settings := starlark.NewDict(len(t.inputs))
	for _, text := range t.inputs {
		key, err := a.transitionKey(t, text)
		if err != nil {
			return nil, err
		}
		v := a.settings[key]
		if v == nil {
			v, err = a.settingDefault(key)
			if err != nil {
				return nil, err
			}
		}
		settings.SetKey(starlark.String(text), v)
	}
	settings.Freeze()
	attr := record("attr", attrs)
	attr.Freeze()
	result, err := starlark.Call(a.thread(t.impl.Name()), t.impl, starlark.Tuple{settings, attr}, nil)
	if err != nil {
		return nil, fmt.Errorf("transition %s: %w", t.impl.Name(), err)
	}
	d, ok := result.(*starlark.Dict)
	if !ok {
		return nil, fmt.Errorf("transition %s must return a dictionary", t.impl.Name())
	}
	return a.transitionBranches(t, d, incoming)
}

func (a *analyzer) transitionBranches(t *transition, d *starlark.Dict, incoming bool) ([]branch, error) {
	items := d.Items()
	if len(items) == 0 {
		return []branch{{key: starlark.None, cfg: a}}, nil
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
		for _, text := range t.outputs {
			value, found, _ := changes.Get(starlark.String(text))
			if !found {
				return nil, fmt.Errorf("missing transition output %s", text)
			}
			key, err := a.transitionKey(t, text)
			if err != nil {
				return nil, err
			}
			def, err := a.settingDefault(key)
			if err != nil {
				return nil, err
			}
			switch key {
			case allowFailuresOption:
				if t.impl != nil {
					return nil, fmt.Errorf("%s requires an analysis test transition", key)
				}
				switch value {
				case starlark.String("True"), starlark.String("true"), starlark.True:
					value = starlark.True
				case starlark.String("False"), starlark.String("false"), starlark.False:
					value = starlark.False
				default:
					return nil, fmt.Errorf("invalid %s: %s", key, value)
				}
			case platformsOption:
				value, err = a.platformOption(value)
				if err != nil {
					return nil, err
				}
			case hostCPUOption, hostPlatformOption, extraToolsOption, runfileLinksOption, runfilesOption, stampOption, coverageOption:
				if equal, _ := starlark.Equal(value, def); !equal {
					return nil, fmt.Errorf("changing %s is unsupported", key)
				}
			case extraPlatformsOption:
				// The only execution platform we can prioritize is the local host.
				list, ok := value.(*starlark.List)
				if !ok || list.Len() > 1 || list.Len() == 1 && list.Index(0) != (labelValue{hostPlatform}) {
					return nil, fmt.Errorf("unsupported extra execution platforms %s", value)
				}
			case suffixOption:
				if v, ok := starlark.AsString(value); value != starlark.None && (!ok || v != "" && !validRepo(v)) {
					return nil, fmt.Errorf("invalid platform suffix %s", value)
				}
			case modeOption:
				switch value {
				case starlark.String("fastbuild"), starlark.String("dbg"), starlark.String("opt"):
				default:
					return nil, fmt.Errorf("invalid compilation mode %s", value)
				}
			case cpuOption:
				if cpu, ok := starlark.AsString(value); !ok || !validRepo(cpu) {
					return nil, fmt.Errorf("invalid cpu %s", value)
				}
			default:
				if _, isLabel := def.(labelValue); isLabel {
					if text, ok := starlark.AsString(value); ok {
						target, err := a.parseLabelMode(t.pkg, text, true)
						if err != nil {
							return nil, err
						}
						value = labelValue{target}
					}
				}
				if settingKind(value) != settingKind(def) {
					return nil, fmt.Errorf("%s: expected %s, got %s", key, settingKind(def), value)
				}
			}
			if current := a.settings[key]; current != nil {
				if equal, _ := starlark.Equal(value, current); equal {
					continue
				}
			}
			if equal, _ := starlark.Equal(value, def); equal {
				delete(next, key)
			} else if a.isExec() && strings.HasPrefix(key, "//command_line_option:") && key != modeOption {
				return nil, fmt.Errorf("changing %s in the execution configuration is unsupported", key)
			} else {
				value.Freeze()
				next[key] = value
			}
		}
		cfg, err := a.configured(next)
		if err != nil {
			return nil, err
		}
		branches = append(branches, branch{item[0], cfg, len(branches)})
	}
	// Bazel's SplitDependencyComparator orders configured dependencies by
	// mnemonic, not by the keys or insertion order of the returned dict.
	if len(branches) > 1 {
		slices.SortStableFunc(branches, func(x, y branch) int {
			return strings.Compare(strings.TrimSuffix(x.cfg.binPrefix(), "/bin/"), strings.TrimSuffix(y.cfg.binPrefix(), "/bin/"))
		})
		branches = slices.CompactFunc(branches, func(x, y branch) bool { return x.cfg == y.cfg })
	}
	return branches, nil
}

func settingText(v starlark.Value) string {
	switch val := v.(type) {
	case starlark.String:
		return string(val)
	case starlark.Bool:
		return strings.ToLower(val.String())
	case labelValue:
		return val.settingKey()
	}
	return v.String()
}

func (p *loader) matchSetting(v starlark.Value, want string) (bool, error) {
	if target, ok := v.(labelValue); ok {
		l, err := p.a.parseLabelMode(p.pkg, want, true)
		return target.label == l, err
	}
	if list, ok := v.(*starlark.List); ok {
		if strings.Contains(want, ",") {
			return false, fmt.Errorf("expected a single string_list entry, got %q", want)
		}
		for item := range list.Elements() {
			if item == starlark.String(want) {
				return true, nil
			}
		}
		return false, nil
	}
	if b, ok := v.(starlark.Bool); ok {
		switch strings.ToLower(want) {
		case "true", "1", "yes", "t", "y":
			return bool(b), nil
		case "false", "0", "no", "f", "n":
			return !bool(b), nil
		}
		return false, fmt.Errorf("invalid boolean setting %q", want)
	}
	return settingText(v) == want, nil
}

// OutputPathMnemonicComputer fingerprints sorted, length-prefixed changes
// from the baseline. CPU, mode and platform suffix are already in the name.
func (a *analyzer) configured(settings starlark.StringDict) (*analyzer, error) {
	base := a.base
	cpu, suffix := "k8", ""
	if a.isExec() {
		base, suffix = a.exec, "exec"
	}
	if len(settings) == 0 {
		return base, nil
	}
	if base.configs == nil {
		base.configs = map[string]*analyzer{base.binPrefix(): base}
	}
	opts := base.opts
	keys := settings.Keys()
	// Bazel 7 fingerprints the execution platform alongside user flags.
	// Bazel 9 already includes the host platform in its exec baseline.
	if a.isExec() && !strings.HasPrefix(a.bazelVersion, "9.") {
		keys = append(keys, platformsOption)
		slices.Sort(keys)
	}
	var encoded []byte
	for _, key := range keys {
		switch key {
		case cpuOption:
			cpu = settingText(settings[key])
			continue
		case modeOption:
			opts.Mode = settingText(settings[key])
			continue
		case suffixOption:
			suffix = settingText(settings[key])
			continue
		}
		// Native test_arg uses Java's unquoted List.toString(), whereas
		// config.string_list retains Starlark's quoted list representation.
		var value string
		switch key {
		case testArgOption:
			var args stringList
			args.Unpack(settings[key])
			value = "[" + strings.Join(args, ", ") + "]"
		case platformsOption, extraPlatformsOption:
			platform := a.defaultPlatform()
			if list, ok := settings[key].(*starlark.List); ok {
				platform = list.Index(0).(labelValue)
			}
			value = "[" + settingText(platform) + "]"
		default:
			value = settingText(settings[key])
		}
		option := key + "=" + value
		encoded = binary.AppendUvarint(encoded, uint64(len(option)))
		encoded = append(encoded, option...)
	}
	dir := "bazel-out/" + cpu + "-" + opts.Mode
	if suffix != "" {
		dir += "-" + suffix
	}
	if len(encoded) > 0 {
		dir += "-ST-" + cache.Digest(encoded)[:12]
	}
	prefix := dir + "/bin/"
	if cfg := base.configs[prefix]; cfg != nil {
		return cfg, nil
	}
	cfg := newAnalyzer(a.analysisState, opts)
	cfg.toolConfig = a.isExec()
	cfg.settings, cfg.prefix = settings, prefix
	if value := settings[platformsOption]; value != nil {
		l := value.(*starlark.List).Index(0).(labelValue)
		var err error
		cfg.platform, err = a.base.platformConstraints(l.label, map[label]bool{}, nil)
		if err != nil {
			return nil, err
		}
	}
	base.configs[prefix] = cfg
	return cfg, nil
}

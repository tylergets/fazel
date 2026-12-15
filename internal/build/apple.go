package build

import (
	"strings"

	"go.starlark.net/starlark"
)

// rules_go constructs its target triple table at load time, including on
// Linux. Bazel 7 exposes native enums; Bazel 9 uses structs and strings.
type applePlatformType string

func (t applePlatformType) Type() string          { return "apple_platform_type" }
func (t applePlatformType) String() string        { return string(t) }
func (t applePlatformType) Freeze()               {}
func (t applePlatformType) Truth() starlark.Bool  { return true }
func (t applePlatformType) Hash() (uint32, error) { return starlark.String(t).Hash() }

type applePlatform struct {
	starlark.HasAttrs
	name string
}

func (p applePlatform) Type() string          { return "apple_platform" }
func (p applePlatform) String() string        { return p.name }
func (p applePlatform) Hash() (uint32, error) { return starlark.String(p.name).Hash() }

var appleCommon7 = appleCommon(false)
var appleCommon9 = appleCommon(true)

func appleCommon(modern bool) starlark.Value {
	platforms, types := starlark.StringDict{}, starlark.StringDict{}
	for name, plist := range map[string]string{
		"macos": "MacOSX", "catalyst": "MacOSX",
		"ios_device": "iPhoneOS", "ios_simulator": "iPhoneSimulator",
		"tvos_device": "AppleTVOS", "tvos_simulator": "AppleTVSimulator",
		"visionos_device": "XROS", "visionos_simulator": "XRSimulator",
		"watchos_device": "WatchOS", "watchos_simulator": "WatchSimulator",
	} {
		family, variant, _ := strings.Cut(name, "_")
		types[family] = applePlatformType(family)
		if modern {
			types[family] = starlark.String(family)
		}
		fields := starlark.StringDict{
			"platform_type": types[family],
			"name_in_plist": starlark.String(plist),
			"is_device":     starlark.Bool(variant != "simulator"),
		}
		if modern {
			fields["name"] = starlark.String(name)
			platforms[name] = record("struct", fields)
		} else {
			platforms[name] = applePlatform{record("struct", fields), strings.ToUpper(name)}
		}
	}
	return record("apple_common", starlark.StringDict{
		"platform":           record("struct", platforms),
		"platform_type":      record("struct", types),
		"Objc":               &provider{key: "Objc"},
		"XcodeVersionConfig": &provider{key: "XcodeVersionConfig"},
		"new_objc_provider":  starlark.NewBuiltin("new_objc_provider", unsupportedBuiltin),
		"apple_toolchain":    constantBuiltin("apple_toolchain", record("apple_toolchain", nil)),
	})
}

// Bazel supplies a host_xcodes target even on Linux. Rules can inspect
// the provider to distinguish an unconfigured host from a missing target.
func (a *analyzer) hostXcodes() label {
	repo := "local_config_xcode"
	if a.graph.Modules["MODULE.bazel"] != "" {
		repo = a.repos.extensionPrefix("bazel_tools", "xcode_configure_extension") + repo
	}
	return label{"external/" + repo, "host_xcodes"}
}

type appleConfiguration struct{ starlark.HasAttrs }

func (appleConfiguration) Type() string { return "apple" }

type xcodeVersionConfig struct{ starlark.HasAttrs }

func (xcodeVersionConfig) Type() string { return "XcodeVersionConfig" }

func (a *analyzer) appleFragment() starlark.Value {
	platforms, _ := appleCommon7.(starlark.HasAttrs).Attr("platform")
	macos, _ := platforms.(starlark.HasAttrs).Attr("macos")
	fields := starlark.StringDict{
		"single_arch_cpu":      starlark.String("x86_64"),
		"single_arch_platform": macos,
	}
	if strings.HasPrefix(a.bazelVersion, "9.") {
		fields["apple_platform_type"] = starlark.String("macos")
		fields["single_arch_platform"] = applePlatform{macos.(starlark.HasAttrs), "macos"}
	} else {
		fields["bitcode_mode"] = starlark.String("none")
	}
	return appleConfiguration{record("apple", fields)}
}

func (a *analyzer) xcodeTarget() target {
	reqs := starlark.NewDict(2)
	for _, key := range []string{"requires-darwin", "supports-xcode-requirements-set"} {
		reqs.SetKey(starlark.String(key), starlark.String(""))
	}
	reqs.Freeze()
	var info starlark.HasAttrs = record("XcodeVersionConfig", starlark.StringDict{
		"xcode_version":  constantBuiltin("xcode_version", starlark.None),
		"availability":   constantBuiltin("availability", starlark.String("unknown")),
		"execution_info": constantBuiltin("execution_info", reqs),
	})
	if !strings.HasPrefix(a.bazelVersion, "9.") {
		info = xcodeVersionConfig{info}
	}
	return target{class: "xcode_config", providers: starlark.StringDict{"XcodeVersionConfig": info}}
}

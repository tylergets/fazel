package integration_test

import (
	"fmt"
	"strings"
	"testing"
)

// Upstream's CPU split prints its results and indexes branches by name.
// Make iteration order and combined native/Starlark fingerprints observable
// in a declared output instead, including a reset to the default settings.
func TestSplitSettings(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":defs.bzl", "flag", "names", "count", "info", "collect")
flag(name = "flag", build_setting_default = False)
names(name = "names", build_setting_default = [])
count(name = "count", build_setting_default = 7)
constraint_setting(name = "tier")
constraint_value(name = "server", constraint_setting = ":tier")
platform(name = "base", constraint_values = [":server"])
platform(name = "worker", parents = [":base"])
config_setting(name = "selected", flag_values = {":names": "b", ":flag": "true"})
info(name = "info", flag = ":flag", names = ":names", count = ":count",
    selected = select({":selected": "yes", ":server": "server", "//conditions:default": "no"}))
collect(name = "report", dep = ":info")`,
		"defs.bzl": `Info = provider(fields = ["value"])
def _value(ctx):
    return [Info(value = ctx.build_setting_value)]
flag = rule(implementation = _value, build_setting = config.bool())
names = rule(implementation = _value, build_setting = config.string_list())
count = rule(implementation = _value, build_setting = config.int())
def _info(ctx):
    return [Info(value = "%s %s %s %s %s %s" % (ctx.var["BINDIR"], ctx.var["TARGET_CPU"],
        ctx.attr.flag[Info].value, ctx.attr.count[Info].value, ctx.attr.names[Info].value, ctx.attr.selected))]
info = rule(implementation = _info, attrs = {
    "flag": attr.label(), "count": attr.label(), "names": attr.label(), "selected": attr.string(),
})
def _split(settings, attr):
    platforms = "//command_line_option:platforms"
    if type(settings[platforms][0]) != "Label":
        fail("expected platform Label")
    return {k: {"//:flag": b, "//:names": n, "//:count": c, "//command_line_option:cpu": cpu,
                platforms: ["//:worker"] if k == "worker" else settings[platforms]}
            for k, b, n, c, cpu in [
                ("bool", True, [], 7, "k8"), ("int", False, [], 1, "k8"),
                ("list", False, ["a", "b"], 7, "k8"), ("cpu", False, [], 7, "x86"),
                ("default", False, [], 7, "k8"), ("combined", True, ["x", "b"], 5, "arm"),
                ("duplicate", True, [], 7, "k8"), ("worker", False, [], 7, "k8"),
            ]}
variants = transition(implementation = _split, inputs = ["//command_line_option:platforms"],
    outputs = ["//:flag", "//:count", "//:names", "//command_line_option:cpu", "//command_line_option:platforms"])
def _collect(ctx):
    out = ctx.actions.declare_file("result")
    ctx.actions.write(out, "".join([k + " " + v[Info].value + "\n" for k, v in ctx.split_attr.dep.items()]))
    return [DefaultInfo(files = depset([out]))]
collect = rule(implementation = _collect, attrs = {
    "dep": attr.label(cfg = variants),
    "_allowlist_function_transition": attr.label(
        default = "@bazel_tools//tools/allowlists/function_transition_allowlist"),
})`,
	}
	ref, dir := t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	want := s.bazel(t, ref, "//:report")
	s.build(t, dir, t.TempDir(), "//:report")
	compare(t, want, dir, ".")
}

// Force a single BUILD file through sixteen configurations. Every variant
// contributes its selected attributes and output directory to the oracle.
func BenchmarkSplitAnalysis(b *testing.B) {
	const rules = `Info = provider(fields = ["text"])
def _setting(ctx):
    return [Info(text = ctx.build_setting_value)]
setting = rule(implementation = _setting, build_setting = config.string())

def _piece(ctx):
    return [Info(text = "%s %s %s %s" % (
        ctx.label.name, ctx.attr.value, ctx.attr.variant[Info].text, ctx.var["BINDIR"]))]
piece = rule(implementation = _piece, attrs = {
    "variant": attr.label(), "value": attr.string(),
})

def _split(settings, attr):
    return {str(i): {"//:variant": "v%d" % i} for i in range(16)}
variants = transition(implementation = _split, inputs = [], outputs = ["//:variant"])

def _collect(ctx):
    out = ctx.actions.declare_file("variants.txt")
    groups = ctx.split_attr.parts
    lines = [k + " " + dep[Info].text for k in sorted(groups.keys()) for dep in groups[k]]
    ctx.actions.write(out, "\n".join(lines))
    return [DefaultInfo(files = depset([out]))]
collect = rule(implementation = _collect, attrs = {
    "parts": attr.label_list(cfg = variants),
    "_allowlist_function_transition": attr.label(
        default = "@bazel_tools//tools/allowlists/function_transition_allowlist"),
})
`
	var build strings.Builder
	build.WriteString(`load(":defs.bzl", "setting", "piece", "collect")
setting(name = "variant", build_setting_default = "none")
config_setting(name = "first", flag_values = {":variant": "v0"})
`)
	for i := range 512 {
		fmt.Fprintf(&build, `piece(name = "p%d", variant = ":variant", value = select({":first": "first", "//conditions:default": "other"}))`+"\n", i)
	}
	build.WriteString(`collect(name = "all_parts", parts = [":p%d" % i for i in range(512)])`)
	files := map[string]string{"WORKSPACE": "", "BUILD": build.String(), "defs.bzl": rules}
	benchmarkFootprint(b, "//:all_parts", 1, func(dir string) { writeWorkspace(b, dir, files) })
}

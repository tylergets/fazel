package integration_test

import (
	"fmt"
	"strings"
	"testing"
)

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

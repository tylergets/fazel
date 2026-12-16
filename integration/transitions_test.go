package integration_test

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

var envTargets = []string{"//:report", "//:dev", "//:env/tools/node", "//:node_path", "//:node_link"}

func envCheckout(t testing.TB) func() string {
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	return func() string {
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + "\n" + `bazel_dep(name = "bazel_env.bzl", version = "0.11.1")
bazel_dep(name = "rules_coreutils", version = "1.0.2")
register_toolchains("@rules_coreutils//coreutils/toolchain/sha256sum:coreutils-amd64-linux-musl",
                    "@rules_coreutils//coreutils/toolchain/chmod:coreutils-amd64-linux-musl")`,
			"format.bzl": `def _formatter(ctx):
    out = ctx.actions.declare_file("format.sh")
    ctx.actions.write(out, "#!/bin/sh\nset -eu\necho " + ctx.var["COMPILATION_MODE"] + """
cat "$RUNFILES_DIR/_main/version"
printf '<%s>\\n' "$@"
""", is_executable = True)
    return [DefaultInfo(executable = out, runfiles = ctx.runfiles(files = ctx.files.data))]
formatter = rule(implementation = _formatter, executable = True, attrs = {"data": attr.label_list(allow_files = True)})`,
			"BUILD": `load("@bazel_env.bzl//:bazel_env.bzl", "bazel_env")
load(":format.bzl", "formatter")
exports_files(["bash.patch"])
bazel_env(name = "env", tools = {"node": "$(NODE_PATH)"},
          toolchains = {"node": "@rules_nodejs//nodejs:toolchain_type", "local": ":sdk"})
bazel_env(name = "dev", tools = {"format": ":formatter", "node": "$(NODE_PATH)"},
          toolchains = {"node": "@rules_nodejs//nodejs:toolchain_type"})
formatter(name = "formatter", data = ["version"],
          args = ["--mode=$(COMPILATION_MODE)", "$(location :version)", "two words", "\"don't\""])
filegroup(name = "sdk", srcs = ["version"])
genrule(name = "node_path", outs = ["node.path"], toolchains = ["@rules_nodejs//nodejs:toolchain_type"],
        cmd = "echo $(NODE_PATH) > $@")
genrule(name = "node_link", srcs = [":env/toolchains/node"], outs = ["node.link"],
        cmd = "readlink $< > $@")
genrule(
    name = "report",
    srcs = [":env.genrule_or_toolchain.local"],
    outs = ["resolved"],
    cmd = select({
        ":env.is_toolchain_type.node": "echo type > $@; cat $< >> $@",
        "//conditions:default": "echo unexpected > $@",
    }),
)`,
			"version": "local SDK\n",
		})
		return dir
	}
}

func envProducts(t testing.TB, dir, tool, local string) map[string]fingerprint {
	repos := filepath.Join(local, "repositories")
	if tool == "bazel" {
		out, err := filepath.EvalSymlinks(filepath.Join(dir, "bazel-out"))
		if err != nil {
			t.Fatal(err)
		}
		// Bazel protects the generated tree even from TempDir cleanup.
		t.Cleanup(func() { os.Chmod(filepath.Join(out, "bazel_env-opt/bin/dev/bin"), 0755) })
		repos = filepath.Join(out, "../../..", "external")
	}
	got := map[string]fingerprint{}
	for _, config := range []string{"k8-fastbuild", "bazel_env-opt", "k8-opt-exec", "k8-opt-ST-f7ead6e6535a", "k8-opt-exec-ST-f7ead6e6535a"} {
		bin := filepath.Join(dir, tool+"-out", config, "bin")
		if tool == "fazel" && config == "k8-fastbuild" {
			bin = filepath.Join(dir, "fazel-bin")
		}
		for name, file := range (project{}).scanWithRepositories(t, bin, dir, repos) {
			got[config+"/"+name] = file
		}
	}
	if len(got) != 17 {
		t.Fatalf("%s: expected seventeen environment and selection products: %v", tool, got)
	}
	return got
}

// bazel_env distinguishes resolved toolchains from toolchain types with
// an aspect, FeatureFlagInfo and a config_setting for each entry. Its
// launcher also applies a second aspect to the transitioned executable.
func TestBazelEnvSelection(t *testing.T) {
	s := setup(t)
	checkout := envCheckout(t)
	ref := checkout()
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", envTargets...)...)
	want := envProducts(t, ref, "bazel", "")
	out := filepath.Join(ref, "bazel-out")
	if data, err := os.ReadFile(filepath.Join(out, "k8-fastbuild/bin/resolved")); err != nil || string(data) != "type\nlocal SDK\n" {
		t.Fatalf("Bazel selection: %q: %v", data, err)
	}
	// Install the upstream trampoline and invoke it after the build and
	// status script have both exited. Its tool needs its own runfiles.
	tool := func(dir string) string {
		if _, err := os.Stat("/usr/bin/env"); os.IsNotExist(err) {
			// In the Nix sandbox run the trampoline's destination with
			// Bash explicitly. Neither upstream shebang can find env.
			return string(run(t, dir, "bash", filepath.Join(dir, ".dev/tools/format"), "user input"))
		}
		return string(run(t, dir, filepath.Join(dir, ".dev/bin/format"), "user input"))
	}
	run(t, ref, "env", "BUILD_WORKSPACE_DIRECTORY="+ref, "bash", filepath.Join(out, "bazel_env-opt/bin/dev.sh"), "update-symlink")
	wantOutput := tool(ref)
	sdk := func(dir string) string {
		bin := filepath.Join(dir, ".dev/toolchains/node/bin/nodejs/bin")
		run(t, bin, "test", "-x", "node")
		return string(run(t, bin, "sha256sum", "node")) + string(run(t, bin, "readlink", "npm", "npx", "corepack"))
	}
	wantNode := sdk(ref)
	if !strings.Contains(wantOutput, "opt\nlocal SDK\n<--mode=opt>") || !strings.HasSuffix(wantOutput, "<user input>\n") {
		t.Fatalf("unexpected Bazel tool output: %q", wantOutput)
	}
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	for _, warm := range []bool{false, true} {
		dir, local := checkout(), t.TempDir()
		flags := []string{"--remote-cache=" + remote.URL, "--remote-upload", "--repository_disable_download"}
		if warm {
			// The remote analysis must carry enough information to restore
			// the SDK without downloading or unpacking the original XZ file.
			omitDistFiles(t, "node-", ".tar.xz")
			// A new worker can already have unrelated outputs. Adopting
			// Bazel's physical bin depth must preserve them.
			writeWorkspace(t, dir, map[string]string{"fazel-bin/previous": "keep\n"})
		}
		st := s.build(t, dir, local, append(flags, envTargets...)...)
		// The upstream dev_all_tools action explicitly sets no-cache.
		if st.Hit != warm || st.Executed+st.Restored != 15 || warm && (st.Restored != 14 || st.Evaluations != 0) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		if warm {
			previous := filepath.Join(dir, "fazel-bin/previous")
			if b, err := os.ReadFile(previous); err != nil || string(b) != "keep\n" {
				t.Fatalf("previous output lost: %q: %v", b, err)
			}
			if err := os.Remove(previous); err != nil {
				t.Fatal(err)
			}
		}
		compareProducts(t, want, envProducts(t, dir, "fazel", local))
		t.Logf("seventeen products match Bazel: %+v", st)
		// Delete the installed tool's runfiles to exercise replacement from
		// the run graph, including a separate worker with immediate cleanup.
		if err := os.Remove(filepath.Join(dir, "fazel-out/bazel_env-opt/bin/dev/tools/format.runfiles/_main/format.sh")); err != nil {
			t.Fatal(err)
		}
		strategy := "local"
		if warm {
			strategy = "isolated"
		}
		got := run(t, dir, s.binary, "run", "--cache-dir="+local, "--remote-cache="+remote.URL, "--remote-upload",
			"--cleanup=immediate", "--spawn_strategy="+strategy, "--repository_disable_download", "//:dev", "--", "print-path")
		if strings.TrimSpace(string(got)) != filepath.Join(dir, ".dev/bin") {
			t.Fatalf("unexpected tool directory: %q", got)
		}
		if actual := tool(dir); actual != wantOutput {
			t.Fatalf("installed tool: got %q, Bazel %q", actual, wantOutput)
		}
		if got := sdk(dir); got != wantNode {
			t.Fatalf("installed Node SDK: got %q, Bazel %q", got, wantNode)
		}
		// The upstream ELF interpreter isn't present in Nix's build sandbox.
		if _, err := os.Stat("/lib64/ld-linux-x86-64.so.2"); err == nil {
			if got := run(t, dir, "./.dev/bin/node", "--version"); string(got) != "v22.23.4\n" {
				t.Fatalf("installed node version: %q", got)
			}
		}
		t.Logf("installed tool matches Bazel: %q", wantOutput)
	}
}

// rules_go adds cgo_off even to linux_amd64. A toolchain that requires
// the target's constraints on the execution platform cannot run there.
func TestGoPlatformToolchains(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	checkout := func() string {
		dir := vitestProject.checkout(t)
		module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
		if err != nil {
			t.Fatal(err)
		}
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + `
bazel_dep(name = "platforms", version = "1.1.0", repo_name = "host_constraints")
bazel_dep(name = "rules_go", version = "0.65.0", repo_name = "io_bazel_rules_go")
bazel_dep(name = "rules_cc", version = "0.2.30")
bazel_dep(name = "rules_shell", version = "0.10.0")
register_toolchains("//:local", "//:all")`,
			"types.bzl": `def _impl(ctx):
    return [platform_common.ToolchainInfo(which = ctx.label.name)]
impl = rule(implementation = _impl)
def _report(ctx):
    out = ctx.actions.declare_file("selected")
    cpus = [dep[platform_common.ConstraintValueInfo] for dep in ctx.attr.cpus]
    active = [cpu for cpu in depset(cpus).to_list() if ctx.target_platform_has_constraint(cpu)]
    setting = ctx.attr.setting[platform_common.ConstraintSettingInfo]
    platforms = [dep[platform_common.PlatformInfo] for dep in ctx.attr.platforms]
    ctx.actions.write(out, "%s %s %s %s %s %s %s %s %s %s\n" % (
        ctx.toolchains["//:kind"].which, ctx.var["BINDIR"], ctx.var["TARGET_CPU"], ctx.attr.goarch,
        active, setting, setting.has_default_constraint_value, depset(platforms).to_list(),
        dir(platforms[0]), json.encode([platforms[0], setting, cpus[0]])))
    return [DefaultInfo(files = depset([out]))]
report = rule(
    implementation = _report,
    toolchains = ["//:kind"],
    exec_compatible_with = ["@io_bazel_rules_go//go/toolchain:amd64"],
    exec_groups = {"tools": exec_group(exec_compatible_with = ["@io_bazel_rules_go//go/toolchain:linux"])},
    attrs = {
        "goarch": attr.string(),
        "platforms": attr.label_list(providers = [platform_common.PlatformInfo]),
        "setting": attr.label(default = "@host_constraints//cpu:cpu", providers = [platform_common.ConstraintSettingInfo]),
        "cpus": attr.label_list(default = ["@io_bazel_rules_go//go/toolchain:amd64", "@io_bazel_rules_go//go/toolchain:arm64", ":host_cpu"]),
    },
)`,
			"BUILD": `load("@libtools//lib:transitions.bzl", "platform_transition_filegroup")
load(":types.bzl", "impl", "report")
exports_files(["bash.patch"])
toolchain_type(name = "kind")
impl(name = "host")
impl(name = "cross_arm")
impl(name = "cross_intel")
constraint_setting(name = "runtime", default_constraint_value = ":standard")
constraint_value(name = "standard", constraint_setting = ":runtime")
toolchain(name = "local", toolchain_type = ":kind", toolchain = ":host", use_target_platform_constraints = True)
toolchain(name = "arm", toolchain_type = ":kind", toolchain = ":cross_arm",
          exec_compatible_with = ["@io_bazel_rules_go//go/toolchain:amd64", ":standard"], target_compatible_with = ["@io_bazel_rules_go//go/toolchain:arm64", ":standard"])
toolchain(name = "intel", toolchain_type = ":kind", toolchain = ":cross_intel",
          exec_compatible_with = ["@host_constraints//cpu:x86_64"], target_compatible_with = ["@io_bazel_rules_go//go/toolchain:amd64"])
toolchain(name = "zz_fallback", toolchain_type = ":kind", toolchain = ":host")
alias(name = "go_arm", actual = "@io_bazel_rules_go//go/toolchain:linux_arm64")
platform(name = "derived", parents = [":go_arm"], constraint_values = [":standard", ":host_cpu"])
report(name = "generate", target_compatible_with = [":selected_cpu"], exec_compatible_with = [":host_cpu"],
       platforms = ["@io_bazel_rules_go//go/toolchain:linux_arm64", ":go_arm", ":derived", "@host_constraints//host"],
       goarch = select({
    "@io_bazel_rules_go//go/platform:linux_amd64": "amd64",
    "@io_bazel_rules_go//go/platform:linux_arm64": "arm64",
}))
alias(name = "selected_cpu", actual = "//constraints:cpu")
alias(name = "host_cpu", actual = "@host_constraints//cpu:x86_64")
platform_transition_filegroup(name = "amd64", target_platform = "@io_bazel_rules_go//go/toolchain:linux_amd64", srcs = [":generate"])
platform_transition_filegroup(name = "arm64", target_platform = "@io_bazel_rules_go//go/toolchain:linux_arm64", srcs = [":generate"])
genrule(name = "compare", srcs = [":amd64", ":arm64", ":generate"], outs = ["combined"], cmd = "cat $(SRCS) > $@",
        target_compatible_with = [":selected_cpu"])
alias(name = "only_arm", actual = "@host_constraints//cpu:aarch64")
report(name = "incompatible", target_compatible_with = [":only_arm"])
config_setting(name = "fast", values = {"compilation_mode": "fastbuild"})
alias(name = "flag_alias", actual = ":fast")
filegroup(name = "invalid", target_compatible_with = [":flag_alias"])`,
			"constraints/BUILD": `alias(name = "cpu", visibility = ["//visibility:public"], actual = select({
    "@host_constraints//cpu:aarch64": "@host_constraints//cpu:aarch64",
    "//conditions:default": "@host_constraints//cpu:x86_64",
}))`,
		})
		return dir
	}
	ref, dir := checkout(), checkout()
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:compare")...)
	local := t.TempDir()
	s.build(t, dir, local, "--repository_disable_download", "//:compare")
	bin, err := filepath.EvalSymlinks(filepath.Join(ref, "bazel-bin"))
	if err != nil {
		t.Fatal(err)
	}
	compare(t, bin, dir, ".")
	for target, message := range map[string]string{
		"//:incompatible": "incompatible target constraints",
		"//:invalid":      "not a constraint value",
	} {
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "--repository_disable_download", target)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), message) {
			t.Fatalf("%s: expected %q: %s (%v)", target, message, out, err)
		}
	}
}

// Upstream's CPU split prints its results and indexes branches by name.
// Make iteration order and combined native/Starlark fingerprints observable
// in a declared output instead, including a reset to the default settings.
func TestSplitSettings(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		// Like rules_rust, use the rule repository's own transition allowlist.
		"tools/allowlists/function_transition_allowlist/BUILD": `package_group(name = "function_transition_allowlist", packages = ["//..."])`,
		"BUILD": `load(":defs.bzl", "DESKTOP", "flag", "names", "count", "info", "collect")
flag(name = "flag", build_setting_default = False)
names(name = "names", build_setting_default = [])
count(name = "count", build_setting_default = 7)
constraint_setting(name = "tier", default_constraint_value = DESKTOP)
alias(name = "mode", actual = ":tier")
constraint_value(name = "desktop", constraint_setting = ":tier")
constraint_value(name = "server", constraint_setting = ":mode")
alias(name = "remote", actual = ":server")
platform(name = "base", constraint_values = [":remote"])
platform(name = "worker", parents = [":base"])
alias(name = "worker_alias", actual = ":worker")
platform(name = "nested", parents = [":worker_alias"], constraint_values = [":desktop"])
config_setting(name = "selected", flag_values = {":names": "b", ":flag": "true"})
info(name = "info", flag = ":flag", names = ":names", count = ":count",
    platforms = [":worker", ":worker_alias", ":nested"],
    tiers = [":desktop", ":remote", ":server"], setting = ":mode", exec_compatible_with = [":desktop"],
    selected = select({":selected": "yes", ":server": "server", "//conditions:default": "no"}))
collect(name = "report", dep = ":info")`,
		"defs.bzl": `DESKTOP = Label(":desktop")
Info = provider(fields = ["value"])
def _value(ctx):
    return [Info(value = ctx.build_setting_value)]
flag = rule(implementation = _value, build_setting = config.bool())
names = rule(implementation = _value, build_setting = config.string_list())
count = rule(implementation = _value, build_setting = config.int())
def _info(ctx):
    setting = ctx.attr.setting[platform_common.ConstraintSettingInfo]
    values = [dep[platform_common.ConstraintValueInfo] for dep in ctx.attr.tiers]
    active = {v: ctx.target_platform_has_constraint(v) for v in values}
    active = [type(setting), setting, setting.has_default_constraint_value, type(values[0]), hasattr(values[0], "label"), active]
    platforms = [dep[platform_common.PlatformInfo] for dep in ctx.attr.platforms]
    active.append({p: type(p) for p in platforms})
    for p in [platforms[0], setting, values[0]]:
        active.append([dir(p), hasattr(p, "label"), p.to_json(), p.to_proto(), json.encode(p), proto.encode_text(p)])
    return [Info(value = "%s %s %s %s %s %s %s" % (ctx.var["BINDIR"], ctx.var["TARGET_CPU"],
        ctx.attr.flag[Info].value, ctx.attr.count[Info].value, ctx.attr.names[Info].value, ctx.attr.selected, active))]
info = rule(implementation = _info, attrs = {
    "tiers": attr.label_list(),
    "platforms": attr.label_list(providers = [platform_common.PlatformInfo]),
    "setting": attr.label(),
    "flag": attr.label(), "count": attr.label(), "names": attr.label(), "selected": attr.string(),
})
def _split(settings, attr):
    platforms = "//command_line_option:platforms"
    if type(settings[platforms][0]) != "Label":
        fail("expected platform Label")
    return {k: {"//:flag": b, "//:names": n, "//:count": c, "//command_line_option:cpu": cpu,
                platforms: ["//:worker"] if k == "worker" else [] if k == "duplicate" else settings[platforms]}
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
        default = Label("//tools/allowlists/function_transition_allowlist")),
})`,
	}
	ref, dir := t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	want := s.bazel(t, ref, "//:report")
	s.build(t, dir, t.TempDir(), "//:report")
	compare(t, want, dir, ".")
}

// Like rules_python's executable rule, read a selected label-keyed dict
// before the transition and forward the native options unchanged.
func TestLabelTransition(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	files := map[string]string{
		"MODULE.bazel": `module(name = "demo")
bazel_dep(name = "platforms", version = "1.1.0")`,
		"BUILD": `load(":defs.bzl", "inspect")
label_flag(name = "runtime", build_setting_default = ":default")
filegroup(name = "default", srcs = ["default.txt"])
filegroup(name = "second", srcs = ["second.txt"])
config_setting(name = "other", flag_values = {":runtime": "//:second"})
config_setting(name = "stamped", values = {"stamp": "1"})
inspect(name = "report", runtime = ":runtime",
    selection = select({":other": "other", "//conditions:default": "base"}),
    stamp = select({":stamped": True, "//conditions:default": False}),
    config_settings = select({"@platforms//os:windows": {}, "//conditions:default": {":runtime": "//:second"}}))`,
		"default.txt": "",
		"second.txt":  "",
		"defs.bzl": `def _change(settings, attr):
    if not hasattr(attr, "selection") or hasattr(attr, "stamp"):
        fail("unexpected incoming attributes", dir(attr))
    if type(settings["//:runtime"]) != "Label" or type(attr.runtime) != "Label":
        fail(settings)
    return settings | {"//:runtime": attr.config_settings[attr.runtime]}
_keys = ["//:runtime"] + ["//command_line_option:" + key for key in [
    "extra_toolchains", "enable_runfiles", "build_runfile_links", "stamp",
]]
_incoming = transition(implementation = _change, inputs = _keys, outputs = _keys)
def _inspect(ctx):
    out = ctx.actions.declare_file("result")
    ctx.actions.write(out, "%s %s %s" % (ctx.var["BINDIR"], ctx.file.runtime.basename, ctx.attr.selection))
    return [DefaultInfo(files = depset([out]))]
inspect = rule(implementation = _inspect, cfg = _incoming, attrs = {
    "runtime": attr.label(allow_single_file = True),
    "selection": attr.string(),
    "stamp": attr.bool(),
    "config_settings": attr.label_keyed_string_dict(),
})`,
	}
	ref, dir, local := t.TempDir(), t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:report")...)
	p := project{name: "label transition", count: 1}
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	for _, warm := range []bool{false, true} {
		st := s.build(t, dir, local, "//:report")
		if st.Hit != warm || warm && st.Restored != 1 {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

// Split dictionaries expose three different views: the flattened target
// dictionary, the per-branch mapping and the ordered list of input files.
func TestSplitDictionaries(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"MODULE.bazel": string(module),
		"BUILD": `load(":rules.bzl", "report")
genrule(name="first", outs=["a"], cmd="echo a > $@")
genrule(name="second", outs=["b"], cmd="echo b > $@")
report(name="summary",
    srcs={"beta":":second", "src":":BUILD", "alpha":":first", "again":":second"},
    deps={":BUILD":"src", ":second":"beta", ":first":"alpha"})`,
		"rules.bzl": `def _modes(settings, attr):
    return {k: {"//command_line_option:compilation_mode":k} for k in ["opt", "dbg"]}
modes = transition(implementation=_modes, inputs=[], outputs=["//command_line_option:compilation_mode"])

def _path(dep):
    return dep.files.to_list()[0].path

def _report(ctx):
    out = ctx.actions.declare_file("report.txt")
    ctx.actions.write(out, "\n".join([str(v) for v in [
        [(k, _path(d)) for k,d in ctx.attr.srcs.items()],
        [(_path(d), v) for d,v in ctx.attr.deps.items()],
        [(k, [(s, _path(d)) for s,d in ds.items()]) for k,ds in ctx.split_attr.srcs.items()],
        [(k, [(_path(d), ctx.attr.deps[d]) for d in ds]) for k,ds in ctx.split_attr.deps.items()],
        [f.path for f in ctx.files.srcs],
        [f.path for f in ctx.files.deps],
    ]]))
    return [DefaultInfo(files=depset([out]))]
report = rule(implementation=_report, attrs={
    "srcs": attr.string_keyed_label_dict(allow_files=True, cfg=modes),
    "deps": attr.label_keyed_string_dict(allow_files=True, cfg=modes),
    "_allowlist_function_transition": attr.label(default="@bazel_tools//tools/allowlists/function_transition_allowlist"),
})`,
	}
	ref, dir := t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:summary")...)
	s.build(t, dir, t.TempDir(), "//:summary")
	p := project{name: "split dictionaries", count: 1}
	compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
}

// The fingerprint must use the canonical name of the external setting,
// sorted after the main one. Splitting back to both declaration defaults
// must also restore the original providers and configuration directory.
func TestExternalLabelSettings(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	files := map[string]string{
		"MODULE.bazel": `module(name = "demo")
bazel_dep(name = "platforms", version = "1.1.0")
bazel_dep(name = "library", repo_name = "lib")
local_path_override(module_name = "library", path = "lib")`,
		"lib/MODULE.bazel": `module(name = "library")`,
		"lib/BUILD": `load(":defs.bzl", "data", "inspect")
package(default_visibility = ["//visibility:public"])
label_setting(name = "setting", build_setting_default = ":first")
data(name = "first")
data(name = "second")
config_setting(name = "other", flag_values = {":setting": ":second"})
inspect(name = "info", group = ":setting",
        selection = select({":other": "other", "//conditions:default": "base"}))`,
		"lib/defs.bzl": `Info = provider(fields = ["value"])
def _data(ctx):
    return [Info(value = ctx.label.name)]
data = rule(implementation = _data)
def _inspect(ctx):
    return [Info(value = "%s %s %s" % (ctx.var["BINDIR"], ctx.attr.group[Info].value, ctx.attr.selection))]
inspect = rule(implementation = _inspect, attrs = {
    "group": attr.label(providers = [Info]), "selection": attr.string(),
})`,
		"BUILD": `load(":defs.bzl", "collect")
label_flag(name = "local", build_setting_default = "@lib//:first")
collect(name = "report", dep = "@lib//:info")`,
		"defs.bzl": `load("@lib//:defs.bzl", "Info")
_keys = [str(Label("@lib//:setting")), "//:local"]
def _select(settings, attr):
    return {k: Label("@lib//:second") for k in _keys}
_second = transition(implementation = _select, inputs = [], outputs = _keys)
def _split(settings, attr):
    return {"base": {k: Label("@lib//:first") for k in _keys}, "other": settings}
_variants = transition(implementation = _split, inputs = _keys, outputs = _keys)
def _collect(ctx):
    out = ctx.actions.declare_file("result")
    ctx.actions.write(out, "".join([k + " " + v[Info].value + "\n" for k, v in ctx.split_attr.dep.items()]))
    return [DefaultInfo(files = depset([out]))]
collect = rule(implementation = _collect, cfg = _second, attrs = {"dep": attr.label(cfg = _variants)})`,
	}
	ref, dir := t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:report")...)
	s.build(t, dir, t.TempDir(), "//:report")
	p := project{name: "external label settings", count: 1}
	compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
}

// The base and transitioned modes must never publish the same checkout
// file. Compare every configured product after a fresh-checkout restore.
func TestModeTransitions(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	files := map[string]string{
		"MODULE.bazel": `module(name = "modes")
bazel_dep(name = "platforms", version = "1.1.0")`,
		"BUILD": `load(":defs.bzl", "variants")
config_setting(name = "optimized", values = {"compilation_mode": "opt"})
genrule(name = "tool", outs = ["mode.txt"], cmd = select({
    ":optimized": "echo optimized $(BINDIR) $(TARGET_CPU) > $@",
    "//conditions:default": "echo $(COMPILATION_MODE) $(BINDIR) $(TARGET_CPU) > $@",
}))
variants(name = "all_modes", dep = ":tool")`,
		"defs.bzl": `_mode, _cpu, _suffix, _host, _platform, _extra = [
    "//command_line_option:" + key for key in [
        "compilation_mode", "cpu", "platform_suffix", "host_cpu", "host_platform", "extra_execution_platforms",
    ]
]
_keys = [_mode, _cpu, _suffix, _host, _platform, _extra]
def _split(settings, attr):
    if settings[_suffix] != None or settings[_extra] or type(settings[_platform]) != "Label":
        fail(settings)
    return {
        "base": settings,
        "optimized": settings | {_mode: "opt"},
        "other": settings | {_mode: "dbg", _cpu: "other", _suffix: "tools"},
        "host": settings | {_mode: "opt", _cpu: settings[_host], _extra: [settings[_platform]]},
    }
split = transition(implementation = _split, inputs = _keys, outputs = _keys)
def _variants(ctx):
    return [DefaultInfo(files = depset(ctx.files.dep))]
variants = rule(implementation = _variants, attrs = {"dep": attr.label(cfg = split)})`,
	}
	ref := t.TempDir()
	writeWorkspace(t, ref, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:all_modes")...)
	cache := t.TempDir()
	for _, warm := range []bool{false, true} {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		st := s.build(t, dir, cache, "--repository_disable_download", "//:all_modes")
		if st.Hit != warm || st.Executed+st.Restored != 4 || warm && st.Restored != 4 {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		for _, config := range []string{"k8-fastbuild", "k8-opt", "other-dbg-tools", "k8-opt-ST-f7ead6e6535a"} {
			p := project{name: config, count: 1}
			bin := filepath.Join(dir, "fazel-out", config, "bin")
			if config == "k8-fastbuild" {
				bin = filepath.Join(dir, "fazel-bin")
			}
			compareProducts(t, p.products(t, filepath.Join(ref, "bazel-out", config, "bin")), p.products(t, bin))
		}
	}
}

// A target's settings cross an execution edge, but native options reset.
// A tool can transition again, including when its own tool is configured.
func TestNestedExecTransitions(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"BUILD": `load(":defs.bzl", "variant", "tool", "report")
variant(name = "variant", build_setting_default = "base")
tool(name = "compiler", own = ":variant", nested = ":variant")
report(name = "report", dep = ":compiler", plain = ":variant")`,
		"defs.bzl": `Info = provider(fields = ["value"])
def _variant(ctx):
    return [Info(value = ctx.build_setting_value + "@" + ctx.var["BINDIR"])]
variant = rule(implementation = _variant, build_setting = config.string())
_mode = "//command_line_option:compilation_mode"
_suffix = "//command_line_option:platform_suffix"
_keys = [_mode, _suffix, "//command_line_option:platforms", "//:variant"]
_allow = attr.label(default = "@bazel_tools//tools/allowlists/function_transition_allowlist")
def _select(settings, attr):
    if settings[_suffix] != "exec":
        fail(settings)
    return settings | {_mode: "dbg", "//:variant": "tool"}
_cfg = transition(implementation = _select, inputs = _keys, outputs = _keys)
def _tool(ctx):
    return [Info(value = ctx.attr.own[Info].value + " nested=" + ctx.attr.nested[Info].value)]
tool = rule(implementation = _tool, cfg = _cfg, attrs = {
    "_allowlist_function_transition": _allow,
    "own": attr.label(),
    "nested": attr.label(cfg = "exec"),
})
def _before(settings, attr):
    return {_mode: "dbg", _suffix: "custom", "//:variant": "target"}
_target = transition(implementation = _before, inputs = [], outputs = [_mode, _suffix, "//:variant"])
def _report(ctx):
    out = ctx.actions.declare_file("report.txt")
    ctx.actions.write(out, ctx.attr.plain[Info].value + " " + ctx.attr.dep[Info].value)
    return [DefaultInfo(files = depset([out]))]
report = rule(implementation = _report, cfg = _target, attrs = {
    "_allowlist_function_transition": _allow,
    "dep": attr.label(cfg = "exec"),
    "plain": attr.label(cfg = "exec"),
})`,
	}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		if version == "" {
			files["WORKSPACE"] = `workspace(name = "demo")`
		} else {
			delete(files, "WORKSPACE")
			files["MODULE.bazel"] = `module(name = "demo")
bazel_dep(name = "platforms", version = "1.1.0")`
		}
		ref, dir := t.TempDir(), t.TempDir()
		writeWorkspace(t, ref, files)
		writeWorkspace(t, dir, files)
		if version == "" {
			s.bazel(t, ref, "//:report")
		} else {
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:report")...)
		}
		s.build(t, dir, t.TempDir(), "--repository_disable_download", "//:report")
		p := project{name: "nested execution settings", count: 1}
		compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

// Many targets share a transitioned runtime. The inputs of its transition
// belong to the runtime's declaration, not to the consuming target.
func BenchmarkIncomingAnalysis(b *testing.B) {
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":defs.bzl", "runtime", "consumer", "report", "variant")
variant(name = "variant", build_setting_default = "default")
[filegroup(name = "asset%d" % i) for i in range(64)]
runtime(name = "shared", assets = [":asset%d" % i for i in range(64)], variant = ":variant")
[consumer(name = "user%d" % i, runtime = ":shared") for i in range(1024)]
report(name = "report", users = [":user%d" % i for i in range(1024)])`,
		"defs.bzl": `Info = provider(fields = ["value"])
def _variant(ctx):
    return [Info(value = ctx.build_setting_value)]
variant = rule(implementation = _variant, build_setting = config.string())
def _select(settings, attr):
    return {"//:variant": "%s-%d" % (settings["//:variant"], len(attr.assets))}
_cfg = transition(implementation = _select, inputs = ["//:variant"], outputs = ["//:variant"])
def _runtime(ctx):
    return [Info(value = ctx.attr.variant[Info].value + " " + ctx.var["BINDIR"])]
runtime = rule(implementation = _runtime, cfg = _cfg, attrs = {
    "assets": attr.label_list(), "variant": attr.label(),
    "_allowlist_function_transition": attr.label(default = "@bazel_tools//tools/allowlists/function_transition_allowlist"),
})
def _consumer(ctx):
    return [Info(value = ctx.label.name + " " + ctx.attr.runtime[Info].value)]
consumer = rule(implementation = _consumer, attrs = {"runtime": attr.label()})
def _report(ctx):
    out = ctx.actions.declare_file("users.txt")
    ctx.actions.write(out, "\n".join([u[Info].value for u in ctx.attr.users]))
    return [DefaultInfo(files = depset([out]))]
report = rule(implementation = _report, attrs = {"users": attr.label_list()})`,
	}
	benchmarkFootprint(b, "//:report", 1, func(dir string) { writeWorkspace(b, dir, files) })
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

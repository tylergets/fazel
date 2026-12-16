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

func writeWorkspace(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for path, contents := range files {
		name := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// The nested formatter's private labels are relative to //tools, not the
// owner in //app. Its aspect also declares a subrule that registers an action.
func TestSubrules(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"MODULE.bazel": string(module) + `register_toolchains("//tools:registered")`,
		"tools/BUILD": `load(":defs.bzl", "settings")
exports_files(["prefix", "format"])
toolchain_type(name = "kind")
settings(name = "impl")
toolchain(name = "registered", toolchain_type = ":kind", toolchain = ":impl")`,
		"tools/prefix": "prefix:",
		"tools/format": "#!" + os.Getenv("EXAMPLES_SHELL") + "\nprintf '%s%s\\n' \"$(<\"$1\")\" \"$2\" > \"$3\"\n",
		"tools/defs.bzl": `def _settings(ctx):
    return [platform_common.ToolchainInfo(tag = "checked")]
settings = rule(implementation = _settings)
_TYPE = Label(":kind")
def _format(ctx, text, *, _prefix, _tool):
    if type(ctx) != "subrule_ctx" or hasattr(ctx, "attr") or type(_tool) != "FilesToRunProvider":
        fail("wrong subrule context")
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.run(executable = _tool, inputs = [_prefix], outputs = [out],
        arguments = [_prefix.path, ctx.toolchains[_TYPE].tag + ":" + text, out.path])
    return out
format_file = subrule(implementation = _format, toolchains = [_TYPE], attrs = {
    "_prefix": attr.label(default = ":prefix", allow_single_file = True),
    "_tool": attr.label(default = ":format", executable = True, cfg = "exec", allow_files = True),
})`,
		"app/BUILD": `load(":defs.bzl", "report", "leaf")
leaf(name = "dep")
report(name = "summary", dep = ":dep")
report(name = "bypass", dep = ":dep")
report(name = "override", dep = ":dep")`,
		"app/defs.bzl": `load("//tools:defs.bzl", "format_file")
def _nested(ctx, *, _prefix):
    return format_file(ctx.label.name + ":" + _prefix.label.name)
nested = subrule(implementation = _nested, subrules = [format_file],
    attrs = {"_prefix": attr.label(default = ":BUILD", allow_files = True)})
def _leaf(ctx):
    return []
leaf = rule(implementation = _leaf)
Data = provider()
def _write(ctx):
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.write(out, ctx.label.name)
    return out
write_file = subrule(implementation = _write)
def _inspect(target, ctx):
    return [Data(file = write_file())]
inspect = aspect(implementation = _inspect, subrules = [write_file])
def _report(ctx):
    if hasattr(ctx.attr, "_prefix"):
        fail("leaked attribute")
    if ctx.label.name == "bypass":
        format_file("bad")
    if ctx.label.name == "override":
        nested(_prefix = None)
    return [DefaultInfo(files = depset([nested(), ctx.attr.dep[Data].file]))]
report = rule(implementation = _report, subrules = [nested],
    attrs = {"dep": attr.label(aspects = [inspect]), "_use_auto_exec_groups": attr.bool(default = True)})`,
	}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		if err := os.Chmod(filepath.Join(dir, "tools/format"), 0755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	ref, dir, disk := checkout(), checkout(), t.TempDir()
	const target = "//app:summary"
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", target)...)
	p := project{name: "nested subrules", count: 2}
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	s.build(t, dir, disk, target)
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	remote := httptest.NewServer(cache.Store{Dir: disk}.Handler())
	defer remote.Close()
	worker, local := checkout(), t.TempDir()
	if st := s.build(t, worker, local, "--remote-cache="+remote.URL, target); !st.Hit || st.Evaluations != 0 || st.Restored != 2 || st.Executed != 0 {
		t.Fatalf("fresh worker: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(worker, "fazel-bin")))
	for name, msg := range map[string]string{"bypass": "must declare", "override": "cannot be overridden"} {
		cmd := exec.Command(s.binary, "build", "--cache-dir="+disk, "//app:"+name)
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), msg) {
			t.Fatalf("%s: %v: %s", name, err, log)
		}
	}
}

// Like rules_android's library outputs, add resource products conditionally.
// Request them by filename so package indexing must run before analysis.
func TestImplicitOutputs(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"MODULE.bazel": `bazel_dep(name="platforms", version="1.1.0")`,
		"tools/BUILD":  "",
		"tools/library.bzl": `def _outputs(name, src, metadata, resources, _suffix, formats):
    if src.package != "app" or type(metadata) != "Label" or type(resources) != "bool" or formats != ["public"]:
        fail("wrong output attributes")
    result = {"library": "%{dirname}lib%{basename}." + _suffix}
    if resources:
        result["symbols"] = "%{name}_symbols/%{src}-%{formats}-%{metadata}.txt"
    return result

def _impl(ctx):
    for output in [ctx.outputs.metadata, ctx.outputs.library, getattr(ctx.outputs, "symbols", None)]:
        if output:
            ctx.actions.write(output, output.short_path + "\n")

_attrs = {
    "src": attr.label(allow_single_file = True),
    "metadata": attr.output(),
    "resources": attr.bool(),
    "formats": attr.string_list(default = ["public"]),
    "_suffix": attr.string(default = "jar"),
}
library = rule(implementation = _impl, attrs = _attrs, outputs = _outputs)
def _mutate(formats):
    formats.append("bad")
    return {}
mutating = rule(implementation = _impl, attrs = _attrs, outputs = _mutate)
plain = rule(implementation = _impl, attrs = _attrs, outputs = {"library": "%{dirname}lib%{basename}.jar"})`,
		"app/src/icon.xml": "<icon/>",
		"app/BUILD": `load("//tools:library.bzl", "library", "plain")
library(name = "sub/ui", src = "src/icon.xml", resources = 1, formats = ("public",), metadata = "ui.dat")
library(name = "base", src = "src/icon.xml", metadata = "base.dat")
plain(name = "sub/core", metadata = "core.dat")
genrule(name = "bundle", outs = ["report"], cmd = "cat $(SRCS) > $@",
    srcs = [":sub/ui_symbols/src/icon-public-ui.dat.txt", ":sub/libui.jar", ":libbase.jar", ":sub/libcore.jar"])`,
		"bad/BUILD": `load("//tools:library.bzl", "library")
config_setting(name = "opt", values = {"compilation_mode": "opt"})
library(name = "bad", resources = select({":opt": True, "//conditions:default": False}))`,
		"mutate/BUILD": `load("//tools:library.bzl", "mutating")
mutating(name = "bad", formats = ["public"])`,
	}
	p := project{name: "implicit outputs", count: 5}
	for _, version := range []string{"7.6.0", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		ref, dir, disk := t.TempDir(), t.TempDir(), t.TempDir()
		writeWorkspace(t, ref, files)
		writeWorkspace(t, dir, files)
		const target = "//app:bundle"
		if version == "7.6.0" {
			s.bazel(t, ref, append(moduleFlags(), target)...)
		} else {
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", target)...)
		}
		want := p.products(t, filepath.Join(ref, "bazel-bin"))
		s.build(t, dir, disk, target)
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		for target, message := range map[string]string{"//bad:bad": "uses a select()", "//mutate:bad": "frozen list"} {
			cmd := exec.Command(s.binary, "build", "--cache-dir="+disk, target)
			cmd.Dir = dir
			if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), message) {
				t.Fatalf("%s: %v: %s", target, err, log)
			}
		}
	}
}

// The default loader must accept symbolic macros without a version override.
// Use Bazel 9 as the oracle: its macro defaults refer to the definition
// package while caller-supplied labels refer to the BUILD package.
func TestSymbolicMacro(t *testing.T) {
	s := setup(t)
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"MODULE.bazel": string(module),
		"BUILD": `exports_files(["bash.patch"])
genrule(name="bundle", srcs=["//app:bundle"], outs=["combined"], cmd="cat $(SRCS) > $@")`,
		"tools/browser_module/BUILD":  `exports_files(["header"])`,
		"tools/browser_module/header": "definition\n",
		"tools/browser_module/defs.bzl": `def _impl(name, visibility, header, srcs, **kwargs):
    if type(srcs) != "select" or type(header) != "Label" or kwargs["data"] != None:
        fail("incorrect symbolic arguments")
    external = Label("@bazel_tools//tools/sh:toolchain_type")
    if external.relative("//tools/sh:toolchain_type") != external or external.relative("//visibility:public") != Label("//visibility:public"):
        fail("wrong relative repository")
    if external.relative("@rules_nodejs//nodejs:toolchain_type") != Label("@rules_nodejs//nodejs:toolchain_type"):
        fail("wrong apparent repository mapping")
    native.filegroup(name=name, visibility=visibility, srcs=[header.relative(":header")] + srcs, **kwargs)

browser_module = macro(
    implementation = _impl,
    inherit_attrs = native.filegroup,
    attrs = {
        "header": attr.label(default = ":header", configurable = False, allow_files = True),
        "output_group": None,
    },
)`,
		"app/BUILD": `load("//tools/browser_module:defs.bzl", "browser_module")
browser_module(name="bundle", srcs=["source"], visibility=["//visibility:public"])`,
		"app/source": "caller\n",
	}
	ref := vitestSDKProject.checkout(t)
	writeWorkspace(t, ref, files)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:bundle")...)
	p := project{name: "symbolic macro", count: 1}
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, files)
		s.build(t, dir, t.TempDir(), "//:bundle")
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

// The same generator macro runs in its own repository and in a consuming
// BUILD package. Neither the macro's definition nor the import alias sets
// the caller's canonical repository name.
func TestMacroRepoName(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"MODULE.bazel": `module(name="factory", repo_name="project")
bazel_dep(name="platforms", version="1.1.0")
bazel_dep(name="generator", version="1.0", repo_name="api")
local_path_override(module_name="generator", path="vendor")`,
		"vendor/MODULE.bazel": `module(name="generator", version="1.0")`,
		"vendor/defs.bzl": `def emit(name):
    names = (native.repo_name(), native.repository_name(), native.package_name())
    native.genrule(name=name, outs=[name+".txt"], cmd="echo %s:%s:%s > $@" % names, visibility=["//visibility:public"])`,
		"vendor/BUILD.bazel": `load(":defs.bzl", "emit")
emit(name="external")`,
		"architect/generated/ionic_api/BUILD.bazel": `load("@api//:defs.bzl", "emit")
emit(name="local")
genrule(name="all_api", srcs=[":local", "@api//:external"], outs=["api.txt"], cmd="cat $(SRCS) > $@")`,
	}
	const target = "//architect/generated/ionic_api:all_api"
	p := project{name: "macro repository names", count: 3}
	local := t.TempDir()
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		ref, dir := t.TempDir(), t.TempDir()
		writeWorkspace(t, ref, files)
		writeWorkspace(t, dir, files)
		if version == "" {
			s.bazel(t, ref, append(moduleFlags(), target)...)
		} else {
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", target)...)
		}
		s.build(t, dir, local, target)
		compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

func TestBuildInfoTransforms(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	files := map[string]string{
		"MODULE.bazel": `bazel_dep(name="platforms", version="1.1.0")`,
		"BUILD": `filegroup(name="cc", srcs=["@bazel_tools//tools/build_defs/build_info:cc_build_info"], output_group="non_redacted_build_info_files")
filegroup(name="java", srcs=["@bazel_tools//tools/build_defs/build_info:java_build_info"], output_group="non_redacted_build_info_files")
filegroup(name="redacted", srcs=["@bazel_tools//tools/build_defs/build_info:cc_build_info"], output_group="redacted_build_info_files")
genrule(name="stamp", srcs=[":cc"], outs=["copy.h"], cmd="cat $(SRCS) > $@")`,
	}
	oracle, root, local := t.TempDir(), t.TempDir(), t.TempDir()
	writeWorkspace(t, oracle, files)
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	const prefix = "external/bazel_tools/tools/build_defs/build_info/"
	p := project{name: "Bazel 9 build info", count: 5}
	for i, epoch := range []string{"1234567890", "1234567891"} {
		t.Setenv("SOURCE_DATE_EPOCH", epoch)
		run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(root, "build", "//:stamp", "//:java")...)
		want := p.products(t, filepath.Join(oracle, "bazel-bin"))
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		args := []string{"--repository_disable_download", "//:stamp", "//:java"}
		if i == 1 {
			// Reconstruct the callbacks on a new worker. Only the two
			// volatile files should refresh; copy.h keeps the first stamp.
			local = t.TempDir()
			args = append([]string{"--remote-cache=" + remote.URL}, args...)
		}
		st := s.build(t, dir, local, args...)
		if st.Hit != (i == 1) || st.Executed != 5-3*i || st.Restored != 3*i || i == 1 && st.Evaluations != 0 {
			t.Fatalf("epoch %s: %+v", epoch, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		t.Logf("epoch %s: five products match Bazel, %+v", epoch, st)
	}
	// The same upstream rule declares both groups even without stamping.
	dir := t.TempDir()
	writeWorkspace(t, dir, files)
	if st := s.build(t, dir, local, "--repository_disable_download", "//:redacted"); st.Executed != 1 {
		t.Fatalf("redacted build: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "fazel-out/volatile-status.txt")); !os.IsNotExist(err) {
		t.Fatalf("unexpected workspace status: %v", err)
	}
	link, err := os.Readlink(filepath.Join(dir, "fazel-bin", prefix, "redacted_file.h"))
	if err != nil || link != filepath.Join(os.Getenv("FAZEL_BAZEL_TOOLS_9"), "tools/build_defs/build_info/templates/redacted_file.h.template") {
		t.Fatalf("redacted link: %q, %v", link, err)
	}
}

func TestWorkspaceStatus(t *testing.T) {
	s := setup(t)
	dir, local := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"WORKSPACE": "",
		"pkg/BUILD": `load(":status.bzl", "status")
status(name="stamp", src="input")`,
		"pkg/input": "first\n",
		"pkg/status.bzl": `def _impl(ctx):
    out = ctx.actions.declare_file("report")
    files = [ctx.info_file, ctx.version_file]
    paths = [repr([f.path, f.short_path, f.dirname, f.root.path, f.is_source, f.owner]) for f in files]
    ctx.actions.run_shell(
        inputs = files + [ctx.file.src],
        outputs = [out],
        use_default_shell_env = True,
        arguments = ["\n".join(paths), out.path, ctx.file.src.path] + [f.path for f in files],
        command = 'echo "$1" > "$2"; cat "$3" "$4" "$5" >> "$2"',
    )
    return [DefaultInfo(files=depset([out]))]
status = rule(implementation=_impl, attrs={"src":attr.label(allow_single_file=True)})`,
	})
	t.Setenv("SOURCE_DATE_EPOCH", "1234567890")
	want := s.bazel(t, dir, "//pkg:stamp")
	s.build(t, dir, local, "//pkg:stamp")
	compare(t, want, dir, "pkg")
	t.Setenv("SOURCE_DATE_EPOCH", "1234567990")
	if st := s.build(t, dir, local, "//pkg:stamp"); !st.Hit || st.Restored != 1 {
		t.Fatalf("volatile status invalidated the action: %+v", st)
	}
	compare(t, want, dir, "pkg")
	writeWorkspace(t, dir, map[string]string{"pkg/input": "second\n"})
	if st := s.build(t, dir, local, "//pkg:stamp"); !st.Hit || st.Executed != 1 {
		t.Fatalf("expected fresh status on input edit: %+v", st)
	}
	compare(t, s.bazel(t, dir, "//pkg:stamp"), dir, "pkg")
}

// Python launchers use computed substitutions over transitive imports.
// Ordinary substitutions run first, and a later edit to the input template
// must be able to reuse the graph without recreating map_each callbacks.
func TestTemplateDict(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	files := map[string]string{
		"MODULE.bazel": `module(name = "demo")
bazel_dep(name = "platforms", version = "1.1.0")`,
		"BUILD": `load(":defs.bzl", "render")
render(name = "report", template = "input")`,
		"input": "%start% %empty%\n",
		"defs.bzl": `def _map(item):
    return None if item == "skip" else [item, "common"]

def _render(ctx):
    values = depset(["last"], transitive = [depset(["first", "skip"])])
    subs = ctx.actions.template_dict().add("%alias%", "%items%")
    subs.add_joined("%items%", values, join_with = ":", map_each = _map,
                    format_joined = "[%s]", uniquify = True)
    subs.add_joined("%empty%", depset(), join_with = "", map_each = _map, format_joined = "{%s}")
    out = ctx.actions.declare_file("rendered")
    ctx.actions.expand_template(template = ctx.file.template, output = out,
        substitutions = {"%start%": "%alias%"}, computed_substitutions = subs)
    return [DefaultInfo(files = depset([out]))]
render = rule(implementation = _render, attrs = {"template": attr.label(allow_single_file = True)})`,
	}
	ref, dir, local := t.TempDir(), t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	args := bazel9Args(t.TempDir(), "build", "//:report")
	p := project{name: "computed template", count: 1}
	for _, edit := range []bool{false, true} {
		if edit {
			for _, root := range []string{ref, dir} {
				writeWorkspace(t, root, map[string]string{"input": "%empty% %items% %alias%\n"})
			}
		}
		run(t, ref, os.Getenv("BAZEL_9"), args...)
		if st := s.build(t, dir, local, "//:report"); st.Hit != edit || st.Executed != 1 {
			t.Fatalf("edit=%v: %+v", edit, st)
		}
		compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

// Exercise a source executable, explicit tool files and argument boundaries.
// The upstream Python generator instead uses an executable target with runfiles.
func TestRunAction(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"pkg/BUILD": `load(":bundle.bzl", "bundle")
bundle(name="bundle", srcs=["b", "a"], tool="write.py", prefix="prefix", out="result")`,
		"pkg/bundle.bzl": `def _resources(os, inputs):
    return {"cpu": 1}

def _describe(src):
    if src.basename == "a":
        return None
    return [src.path, src.basename]

def _impl(ctx):
    args = ctx.actions.args().add(ctx.outputs.out).add(ctx.file.prefix)
    args.add_all(ctx.files.srcs)
    args.add_all("--files", depset(ctx.files.srcs), map_each = _describe, before_each = "-i")
    args.add_all("--skip", [ctx.files.srcs[1]], map_each = _describe)
    args.add(ctx.file.prefix, format = "--prefix=%%/%s")
    args.add_all("--inputs", ctx.files.srcs * 2, format_each = "l=%s", before_each = "-src", uniquify = True, terminate_with = "--")
    args.add_joined("--paths", depset(ctx.files.srcs), join_with = ":", format_each = "/%s", format_joined = "[%s]")
    args.add_joined("--empty", [], join_with = ",", omit_if_empty = False)
    ctx.actions.run(
        executable = ctx.executable.tool,
        inputs = depset(ctx.files.srcs),
        tools = [ctx.file.prefix],
        outputs = [ctx.outputs.out],
        arguments = [args, "literal $HOME *", ""],
        env = {"NOTE": "quoted value"},
    )
    reports = [ctx.outputs.out]
    for name, default, override in [("empty", False, False), ("default", True, False), ("override", True, True)]:
        out = ctx.actions.declare_file(name + ".txt")
        env = {"NOTE": "shell = value"}
        if override:
            env["PATH"] = "/override"
        ctx.actions.run_shell(
            outputs = [out],
            tools = [ctx.file.prefix],
            arguments = [out.path],
            command = 'echo "$NOTE:$PATH:${LC_ALL:-unset}" > "$1"',
            env = env,
            use_default_shell_env = default,
            resource_set = _resources,
        )
        env["NOTE"] = "later"
        reports.append(out)
    return [DefaultInfo(files = depset(reports))]

bundle = rule(implementation=_impl, attrs={
    "srcs": attr.label_list(allow_files=True),
    "tool": attr.label(executable=True, allow_files=True, cfg="exec"),
    "prefix": attr.label(allow_single_file=True),
    "out": attr.output(),
})`,
		"pkg/write.py": "#!" + os.Getenv("FAZEL_PYTHON") + `
import os, sys
from pathlib import Path
_, out, prefix, first, second, *mapped, literal, empty = sys.argv
Path(out).write_text(repr([os.getenv("PATH"), os.environ["NOTE"], mapped, literal, empty,
                           *[Path(f).read_text() for f in (prefix, first, second)]]))
`,
		"pkg/prefix": "start", "pkg/a": "first", "pkg/b": "second",
	}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		if err := os.Chmod(filepath.Join(dir, "pkg/write.py"), 0755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	cache := t.TempDir()
	for _, prefix := range []string{"start", "changed"} {
		files["pkg/prefix"] = prefix
		want := s.bazel(t, checkout(), "//pkg:bundle")
		for _, strategy := range []string{"isolated", "local"} {
			dir := checkout()
			st := s.build(t, dir, cache, "--spawn_strategy="+strategy, "//pkg:bundle")
			if st.Executed != 4 {
				t.Fatalf("stale action for tool input %q: %+v", prefix, st)
			}
			compare(t, want, dir, "pkg")
		}
	}
}

// Switching the selected input must re-stage the entire declaration and
// replace the mask, including when the previous hint came from another worker.
func TestUnusedInputsSwitch(t *testing.T) {
	s := setup(t)
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":pick.bzl", "pick")
pick(name="value", srcs=["select", "left file", "right file"])`,
		"pick.bzl": `def _impl(ctx):
    out = ctx.actions.declare_file("result")
    unused = ctx.actions.declare_file("unused")
    ctx.actions.run(
        executable = "` + os.Getenv("FAZEL_PYTHON") + `",
        inputs = ctx.files.srcs, outputs = [out, unused], unused_inputs_list = unused,
        arguments = ["-c", """from pathlib import Path
import sys
chosen = Path("select").read_text()
Path(sys.argv[1]).write_bytes(Path(chosen).read_bytes())
Path(sys.argv[2]).write_text("right file" if chosen == "left file" else "left file")
""", out.path, unused.path],
    )
    return [DefaultInfo(files=depset([out]))]
pick = rule(implementation=_impl, attrs={"srcs": attr.label_list(allow_files=True)})`,
		"left file": "left", "right file": "right",
	}
	for _, change := range []struct {
		path, text, want string
		runs             int
	}{
		{"select", "left file", "left", 1},
		{"right file", "updated", "left", 0},
		{"select", "right file", "updated", 1},
		{"left file", "old", "updated", 0},
		{"right file", "final", "final", 1},
	} {
		files[change.path] = change.text
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		st := s.build(t, dir, t.TempDir(), "--spawn_strategy=isolated", "--remote-cache="+remote.URL, "--remote-upload", "//:value")
		got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/result"))
		if err != nil || string(got) != change.want || st.Executed != change.runs || st.Restored != 1-change.runs {
			t.Fatalf("after %s: %q, %v, %+v", change.path, got, err, st)
		}
	}
}

func TestShellExecutable(t *testing.T) {
	s := setup(t)
	dir, local, shell := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "shell")
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":shell.bzl", "probe")
probe(name="probe")
genrule(name="native", outs=["native.txt"], cmd='echo "$$WRAPPED" > $@')`,
		"shell.bzl": `def _impl(ctx):
    text = ctx.actions.declare_file("static.txt")
    out = ctx.actions.declare_file("shell.txt")
    ctx.actions.write(text, "static")
    ctx.actions.run_shell(outputs=[out], arguments=[out.path], command='echo "$WRAPPED" > "$1"')
    return [DefaultInfo(files=depset([text, out]))]
probe = rule(implementation=_impl)`,
	}
	writeWorkspace(t, dir, files)
	args := []string{"--shell_executable=" + shell, "//:probe", "//:native"}
	for i, value := range []string{"first", "other"} {
		wrapper := "#!" + os.Getenv("BAZEL_SH") + "\nexport WRAPPED=" + value + "\nexec " + os.Getenv("BAZEL_SH") + " \"$@\"\n"
		if err := os.WriteFile(shell, []byte(wrapper), 0755); err != nil {
			t.Fatal(err)
		}
		ref := t.TempDir()
		writeWorkspace(t, ref, files)
		want := s.bazel(t, ref, args...)
		if st := s.build(t, dir, local, args...); st.Hit != (i > 0) || st.Executed != 3-i || st.Restored != i {
			t.Fatalf("shell %s: %+v", value, st)
		}
		compare(t, want, dir, ".")
	}
}

// Overlapping producers are shareable only when the entire action matches.
func TestSharedActions(t *testing.T) {
	s := setup(t)
	dir, cache := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":outputs.bzl", "outputs")
outputs(name = "shared")
outputs(name = "partial")
outputs(name = "inputs")
outputs(name = "command")
outputs(name = "environment")
outputs(name = "mode")
outputs(name = "mnemonic")`,
		"input": "extra",
		"outputs.bzl": `def _outputs(ctx):
    case = ctx.label.name
    a = ctx.actions.declare_file(case + ".out")
    if case == "mode":
        ctx.actions.write(a, "script")
        ctx.actions.write(a, "script", is_executable = True)
        return [DefaultInfo(files = depset([a]))]
    b = ctx.actions.declare_file(case + ".extra")
    command = ": > " + a.path + "; : > " + b.path
    ctx.actions.run_shell(outputs = [a, b], command = command, mnemonic = "Create")
    ctx.actions.run_shell(
        outputs = [a] if case == "partial" else [a, b, b],
        inputs = [ctx.file.src] if case == "inputs" else [],
        use_default_shell_env = case == "environment",
        command = command + " && true" if case == "command" else command,
        mnemonic = "Other" if case == "mnemonic" else "Create",
        progress_message = "Second registration",
    )
    return [DefaultInfo(files = depset([a, b]))]

outputs = rule(implementation = _outputs, attrs = {
    "src": attr.label(default = "input", allow_single_file = True),
})`,
	})
	if st := s.build(t, dir, cache, "//:shared"); st.Executed != 1 || st.Restored != 0 {
		t.Fatalf("expected a single producer: %+v", st)
	}
	for _, name := range []string{"partial", "inputs", "command", "mnemonic", "environment", "mode"} {
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cache, "//:"+name)
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "conflicting output bazel-out/k8-fastbuild/bin/"+name+".out") {
			t.Fatalf("%s: expected conflicting output: %v %s", name, err, log)
		}
	}
}

// Record the command line as well as the bytes read from each response
// file. Bazel can leave the private .params files in its output directory.
func TestParamFiles(t *testing.T) {
	s := setup(t)
	checkout := func(version string) string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"BUILD": `load(":params.bzl", "bundle")
bundle(name="bundle", src="version")`,
			"version": version,
			"params.bzl": `def _impl(ctx):
    a = ctx.actions
    tree = a.declare_directory("generated")
    a.run_shell(
        inputs = [ctx.file.src], outputs = [tree], use_default_shell_env = True,
        arguments = [ctx.file.src.path, tree.path],
        command = """mkdir -p "$2"; touch "$2/a b" "$2/$(cat "$1")" """,
    )
    listing = a.declare_file("listing")
    paths = a.args().add_all("--inputs", [tree], before_each = "-i")
    paths.add_joined([tree], join_with = ":")
    paths.set_param_file_format("multiline")
    a.write(listing, paths)
    shell = a.args().add_all(["", "a b", "x'y", "~home", "a~b", "@%-_+:,./", "$HOME", "café"])
    shell.add("--pair", "x=y")
    shell.add("--label", ctx.label).add_all([Label("@bazel_tools//:x"), 123, True, False, None])
    quoted = a.declare_file("quoted")
    a.write(quoted, shell)
    flags = a.args().add("positional").add("--opt", "one two")
    flags.add_all("--files", [tree], before_each = "-i")
    flags.add_joined("--joined", ["a", "b"], join_with = ",").add("-v")
    flags.set_param_file_format("flag_per_line")
    small = a.args().add("small").use_param_file("@%s")
    large = a.args().add_all(["long value"] * 5000).use_param_file("@%s")
    report = a.declare_file("result.txt")
    a.run_shell(
        inputs = [tree], outputs = [report], use_default_shell_env = True,
        env = {"NOTE": "deferred shell"},
        arguments = [
            report.path, small, shell.use_param_file("@%s", use_always = True),
            "between", paths.use_param_file("--file=%s", use_always = True),
            flags.use_param_file("@%s", use_always = True), large, "end",
        ],
        command = """set -eu
out=$1; shift
echo "$NOTE" > "$out"
for arg; do
    echo "<$arg>"
    case "$arg" in
        @*) cat "${arg#@}" ;;
        --file=*) cat "${arg#--file=}" ;;
    esac
done >> "$out"
""",
    )
    return [DefaultInfo(files=depset([report, listing, quoted]))]
bundle = rule(implementation=_impl, attrs={"src": attr.label(allow_single_file=True)})`,
		})
		return dir
	}
	oracle := func(version string) map[string]fingerprint {
		dir := checkout(version)
		bin := s.bazel(t, dir, "//:bundle")
		if err := os.Chmod(filepath.Join(bin, "generated"), 0755); err != nil {
			t.Fatal(err)
		}
		return project{}.scan(t, bin, dir)
	}
	initial, changed := oracle("first"), oracle("second")
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	for _, strategy := range []string{"local", "isolated"} {
		local := t.TempDir()
		for _, step := range []struct {
			version string
			want    map[string]fingerprint
			runs    int
		}{{"first", initial, 4}, {"first", initial, 0}, {"second", changed, 3}} {
			dir := checkout(step.version)
			if step.runs == 0 {
				local = t.TempDir()
			}
			st := s.build(t, dir, local, "--spawn_strategy="+strategy, "--remote-cache="+remote.URL, "--remote-upload", "//:bundle")
			if st.Executed != step.runs || st.Restored+st.Executed != 4 || step.runs < 4 && !st.Hit {
				t.Fatalf("%s expected %d executions: %+v", strategy, step.runs, st)
			}
			got := project{}.scan(t, filepath.Join(dir, "fazel-bin"), dir)
			compareProducts(t, step.want, got)
			compareProducts(t, got, step.want)
			t.Logf("%s: %d Bazel products matched: %+v", strategy, len(got), st)
		}
	}
}

// One action emits a manifest and two trees. Pass them through a native
// filegroup so the consumer has to recover each artifact's type.
func TestMixedOutputs(t *testing.T) {
	s := setup(t)
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"BUILD": `load(":bundle.bzl", "bundle", "inspect")
bundle(name="bundle", src="version")
filegroup(name="group", srcs=[":bundle"])
inspect(name="inspect", srcs=[":group"], extra="extra")`,
			"version":      "first\n",
			"extra":        "original\n",
			"settings.bzl": `SKIP = ".txt"`,
			"bundle.bzl": `load(":settings.bzl", _SKIP = "SKIP")

def _bundle(ctx):
    manifest = ctx.actions.declare_file("manifest")
    assets = ctx.actions.declare_directory("assets")
    types = ctx.actions.declare_directory("types")
    empty = ctx.actions.declare_directory("empty")
    ctx.actions.run_shell(
        inputs = [ctx.file.src],
        outputs = [manifest, assets, types, empty],
        arguments = [ctx.file.src.path, manifest.path, assets.path, types.path, empty.path],
        use_default_shell_env = True,
        command = """set -eu
cp "$1" "$2"
mkdir -p "$3/sub" "$4" "$5"
touch "$3/sub file" "$3/sub.txt"
head -c 1048581 /dev/zero > "$3/sub/blob"
cp "$1" "$3/sub/$(cat "$1")"
echo 'export type T = number;' > "$4/main.d.ts"
""",
    )
    return [DefaultInfo(files=depset([manifest, assets, types, empty]))]

def _describe(f):
    if f.basename.endswith(_SKIP):
        return None
    metadata = struct(paths=(f.short_path, f.tree_relative_path), fields={"owner": f.owner.name, "ext": f.extension})
    return [f.short_path, proto.encode_text(metadata)]

def _inspect(ctx):
    prefix = ctx.label.name + ":child="
    def _children(f, expander):
        return [prefix + e.tree_relative_path for e in expander.expand(f)]

    manifest, assets, types, empty = ctx.files.srcs
    if manifest.is_directory or not assets.is_directory or not types.is_directory:
        fail("incorrect file types")
    out = ctx.actions.declare_file("report")
    summary = ctx.actions.declare_directory("summary")
    paths = ctx.actions.args().add("start")
    paths.add_all("--empty", [empty], terminate_with = "end")
    paths.add_all("--files", [assets, manifest, types, assets], before_each = "-i", uniquify = True)
    paths.add_joined("--joined", ctx.files.srcs, join_with = ":", format_each = "/%s")
    paths.add_all([assets], expand_directories = False)
    paths.add_joined("--mapped", [assets, types], map_each = _describe, join_with = ":")
    paths.add_all("--manual", [assets, empty], map_each = _children, allow_closure = True, expand_directories = False)
    ctx.actions.run(
        executable = "bash",
        inputs = ctx.files.srcs + [ctx.file.extra],
        outputs = [summary, out],
        use_default_shell_env = True,
        arguments = ["-c", """set -eu
cat "$1" "$2/sub/$(cat "$1")" "$3/main.d.ts" "$4" > "$5"
sha256sum < "$2/sub/blob" >> "$5"
if [ "$(cat "$4")" = mutate ]; then
    chmod u+w "$2/sub/blob"
    echo changed > "$2/sub/blob"
fi
printf '<%s>\\n' "${@:7}" >> "$5"
mkdir -p "$6"
sha256sum < "$5" > "$6/digest"
""", "", manifest.path, assets.path, types.path, ctx.file.extra.path, out.path, summary.path, paths, "end"],
    )
    return [DefaultInfo(files=depset([out, summary]))]

bundle = rule(implementation=_bundle, attrs={"src": attr.label(allow_single_file=True)})
inspect = rule(implementation=_inspect, attrs={"srcs": attr.label_list(), "extra": attr.label(allow_single_file=True)})`,
		})
		return dir
	}
	oracle := func(version, extra, settings string) map[string]fingerprint {
		dir := checkout()
		writeWorkspace(t, dir, map[string]string{"version": version, "extra": extra, "settings.bzl": settings})
		bin := s.bazel(t, dir, "//:inspect")
		for _, tree := range []string{"assets", "assets/sub", "types", "empty", "summary"} {
			if err := os.Chmod(filepath.Join(bin, tree), 0755); err != nil {
				t.Fatal(err)
			}
		}
		return project{}.scan(t, bin, dir)
	}
	want := oracle("first\n", "original\n", `SKIP = ".txt"`)
	check := func(dir string, want map[string]fingerprint) {
		t.Helper()
		got := project{}.scan(t, filepath.Join(dir, "fazel-bin"), dir)
		compareProducts(t, want, got)
		compareProducts(t, got, want)
	}
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	for _, strategy := range []string{"local", "isolated"} {
		flags := []string{"--spawn_strategy=" + strategy, "--remote-cache=" + remote.URL, "//:inspect"}
		dir := checkout()
		cold := s.build(t, dir, t.TempDir(), append([]string{"--remote-upload"}, flags...)...)
		if cold.Executed != 2 {
			t.Fatalf("cold %s: %+v", strategy, cold)
		}
		check(dir, want)
		dir, local := checkout(), t.TempDir()
		st := s.build(t, dir, local, flags...)
		if !st.Hit || st.Evaluations != 0 || st.Restored != 2 || st.Executed != 0 {
			t.Fatalf("fresh %s: %+v", strategy, st)
		}
		check(dir, want)
		t.Logf("%s: %d Bazel products matched; fresh HTTP worker: %+v", strategy, len(want), st)
		// Lose the only large payload while retaining the producer's
		// manifest and the other tree. The consumer can still be a hit
		// once the producer has regenerated the complete output set.
		if err := filepath.WalkDir(local, func(path string, entry os.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			info, err := entry.Info()
			if err == nil && info.Size() > 1<<20 {
				return os.Truncate(path, 64)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		st = s.build(t, dir, local, flags[0], "//:inspect")
		if !st.Hit || st.Executed != 1 || st.Restored != 1 {
			t.Fatalf("damaged tree %s: %+v", strategy, st)
		}
		check(dir, want)
		// Adding an entry to a small tree must invalidate its local stamp
		// even if every previously published file is still intact.
		writeWorkspace(t, dir, map[string]string{"fazel-bin/types/stale.d.ts": "obsolete\n"})
		st = s.build(t, dir, local, flags[0], "//:inspect")
		if !st.Hit || st.Restored != 2 {
			t.Fatalf("dirty tree %s: %+v", strategy, st)
		}
		check(dir, want)
		// The consumer may change its private copy, never the verified
		// producer output, even when staging uses filesystem snapshots.
		writeWorkspace(t, dir, map[string]string{"extra": "mutate\n"})
		st = s.build(t, dir, local, flags[0], "//:inspect")
		report, err := os.ReadFile(filepath.Join(dir, "fazel-bin/report"))
		if err != nil || !strings.Contains(string(report), "mutate\n") || st.Executed != 1 || st.Restored != 1 {
			t.Fatalf("restaged %s: %+v: %s: %v", strategy, st, report, err)
		}
		const blob = "assets/sub/blob"
		if got := (project{}).scan(t, filepath.Join(dir, "fazel-bin"), dir); got[blob] != want[blob] {
			t.Fatal("consumer changed the published tree")
		}
		if strategy == "local" {
			writeWorkspace(t, dir, map[string]string{"version": "second\n", "extra": "edited\n"})
			st = s.build(t, dir, local, flags[0], "//:inspect")
			if !st.Hit || st.Executed != 2 {
				t.Fatalf("producer edit: %+v", st)
			}
			check(dir, oracle("second\n", "edited\n", `SKIP = ".txt"`))
			// Only the callback's imported constant changed. Its action
			// must miss even though every input tree still matches.
			const changed = `SKIP = ".ts"`
			writeWorkspace(t, dir, map[string]string{"settings.bzl": changed})
			st = s.build(t, dir, local, flags[0], "//:inspect")
			if st.Hit || st.Executed != 1 || st.Restored != 1 {
				t.Fatalf("mapper edit: %+v", st)
			}
			check(dir, oracle("second\n", "edited\n", changed))
		}
	}
}

// Neither destination exists. The action consuming the links should see
// the same normalized paths as a caller inspecting the published outputs.
func TestUnresolvedLinks(t *testing.T) {
	s := setup(t)
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"BUILD": `load(":links.bzl", "links")
links(name="links")
genrule(name="read", srcs=[":links"], outs=["paths"], cmd="readlink $(SRCS) > $@")`,
			"links.bzl": `def _links(ctx):
    outputs = []
    for name, dest in [("absolute", "/missing//sdk/../bin/python3"), ("relative", "./missing//dir/../tool/")]:
        out = ctx.actions.declare_symlink(name)
        ctx.actions.symlink(output=out, target_path=dest)
        outputs.append(out)
    return [DefaultInfo(files=depset(outputs))]
links = rule(implementation=_links)`,
		})
		return dir
	}
	ref := s.bazel(t, checkout(), "//:read")
	want, err := os.ReadFile(filepath.Join(ref, "paths"))
	if err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	for _, strategy := range []string{"isolated", "local"} {
		dir := checkout()
		s.build(t, dir, local, "--spawn_strategy="+strategy, "//:read")
		bin := filepath.Join(dir, "fazel-bin")
		got, err := os.ReadFile(filepath.Join(bin, "paths"))
		if err != nil || string(got) != string(want) {
			t.Fatalf("%s: got %q, want %q: %v", strategy, got, want, err)
		}
		for _, name := range []string{"absolute", "relative"} {
			dest, err := os.Readlink(filepath.Join(ref, name))
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.Readlink(filepath.Join(bin, name)); err != nil || got != dest {
				t.Fatalf("%s %s: got %q, want %q: %v", strategy, name, got, dest, err)
			}
		}
	}
}

// The consumer sees only a tree, never the generated file its link names.
// Changing the linked bytes leaves every path and link spelling unchanged.
func TestTreeLinkInputs(t *testing.T) {
	s := setup(t)
	for _, strategy := range []string{"local", "isolated"} {
		dir, local := t.TempDir(), t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"BUILD": `load(":links.bzl", "links")
genrule(name="payload", srcs=["src"], outs=["blob"], cmd="cat $< > $@")
links(name="tree", src=":payload", link="../blob")
links(name="bad", src=":payload", link="../other")
genrule(name="read", srcs=[":tree","extra"], outs=["out"], cmd="cat $(location :tree)/link $(location extra) > $@")`,
			"links.bzl": `def _links(ctx):
    out = ctx.actions.declare_directory(ctx.label.name)
    ctx.actions.run_shell(inputs=[ctx.file.src], outputs=[out], use_default_shell_env=True,
                          arguments=[ctx.attr.link, out.path], command='ln -s "$1" "$2/link"')
    return [DefaultInfo(files=depset([out]))]
links = rule(implementation=_links, attrs={"src":attr.label(allow_single_file=True), "link":attr.string()})`,
		})
		flag := "--spawn_strategy=" + strategy
		for _, step := range []struct {
			src, extra string
			hits       int
		}{{"one", "A", 0}, {"one", "B", 2}, {"two", "B", 0}} {
			writeWorkspace(t, dir, map[string]string{"src": step.src, "extra": step.extra})
			st := s.build(t, dir, local, flag, "//:read")
			data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/out"))
			if err != nil || string(data) != step.src+step.extra || st.Restored != step.hits {
				t.Fatalf("%s %+v: %q %v, %+v", strategy, step, data, err, st)
			}
		}
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, flag, "//:bad")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "invalid tree link") {
			t.Fatalf("%s: expected undeclared link rejection: %v: %s", strategy, err, log)
		}
	}
}

// Targets passed to expand_location supplement the rule's own prerequisites.
// Only explicitly passed data labels are visible, even in the same package.
func TestRuleLocations(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": `workspace(name="demo")`,
		"pkg/BUILD": `load(":paths.bzl", "paths")
filegroup(name="both", srcs=["z", "a b"])
alias(name="pair", actual=":both")
genrule(name="list", srcs=[":pair"], outs=["files"], cmd="printf '%s\\n' $(locations :pair) > $@")
genrule(name="tool", outs=["bin/tool"], cmd="echo OK > $@", executable=True)
paths(name="report", srcs=[":pair"], deps=["dep"], implementation_deps=["impl"],
      tools=[":tool"], extra=["extra"], out="dist/report", values=[
          "$(locations :pair) $(locations :both)",
          "$(location dep) $(location impl) $(execpath :tool)",
          "$(rootpath :dist/report) $(rlocationpath //pkg:dist/report) $HOME",
          "$(location extra)",
      ])
paths(name="invalid", data=["extra"], values=["$(location extra)"], out="bad")`,
		"pkg/paths.bzl": `def _paths(ctx):
    targets = ctx.attr.srcs + ctx.attr.extra
    lines = [ctx.expand_location(v, targets = targets) for v in ctx.attr.values]
    ctx.actions.write(ctx.outputs.out, "\n".join(lines) + "\n")
paths = rule(implementation=_paths, attrs={
    "srcs": attr.label_list(allow_files=True),
    "deps": attr.label_list(allow_files=True),
    "implementation_deps": attr.label_list(allow_files=True),
    "tools": attr.label_list(cfg="exec"),
    "data": attr.label_list(allow_files=True),
    "extra": attr.label_list(allow_files=True),
    "values": attr.string_list(),
    "out": attr.output(),
})`,
		"pkg/z": "", "pkg/a b": "", "pkg/dep": "", "pkg/impl": "", "pkg/extra": "",
	}
	ref, dir, cache := t.TempDir(), t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	p := project{name: "rule locations", count: 2}
	want := p.products(t, s.bazel(t, ref, "//pkg:report", "//pkg:list"))
	s.build(t, dir, cache, "//pkg:report", "//pkg:list")
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cache, "//pkg:invalid")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "//pkg:extra is not a declared input") {
		t.Fatalf("expected undeclared location: %v %s", err, log)
	}
}

// Like run_binary, expand each argument separately with the entire source
// list in scope. Only the small configuration file is named by the arguments.
func BenchmarkLocationAnalysis(b *testing.B) {
	s := setup(b)
	dir := b.TempDir()
	files := map[string]string{
		"WORKSPACE": "",
		"pkg/BUILD": `load(":args.bzl", "args")
filegroup(name="assets", srcs=glob(["assets/*"]))
args(name="bundle", srcs=[":assets", "config"], out="bundle.args",
     options=["--option%d=$(execpath :config)" % i for i in range(512)])`,
		"pkg/config": "config",
		"pkg/args.bzl": `def _args(ctx):
    lines = [ctx.expand_location(arg, targets=ctx.attr.srcs) for arg in ctx.attr.options]
    ctx.actions.write(ctx.outputs.out, "\n".join(lines))
args = rule(implementation=_args, attrs={
    "srcs": attr.label_list(allow_files=True),
    "options": attr.string_list(),
    "out": attr.output(),
})`,
	}
	for i := range 4096 {
		files[fmt.Sprintf("pkg/assets/%d", i)] = ""
	}
	writeWorkspace(b, dir, files)
	const target = "//pkg:bundle"
	run(b, dir, "bazel", bazelArgs(b.TempDir(), true, target)...)
	p := project{name: "location arguments", count: 1}
	want := p.products(b, filepath.Join(dir, "bazel-bin"))
	benchmarkAnalysis(b, s, func(tool suite, _ int) int64 {
		st := tool.build(b, dir, b.TempDir(), target)
		if st.Hit || st.Evaluations != 1 || st.Executed != 1 {
			b.Fatalf("expected cold argument expansion: %+v", st)
		}
		compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
		return st.Analysis
	})
}

// A single C++ label is both a target and an exec tool. Its generated header
// selects a value in the dependency's configuration. Target flags must not
// leak into the tool, even when the target itself is optimized.
func TestExecTransition(t *testing.T) {
	s := setup(t)
	cache := t.TempDir()
	files := map[string]string{
		"WORKSPACE": `workspace(name="demo")`,
		"BUILD": `load(":generate.bzl", "generate", "settings")
config_setting(name="optimized", values={"compilation_mode": "opt"})
genrule(name="header", outs=["mode.h"], cmd=select({
    ":optimized": "echo '#define MODE 1' > $@",
    "//conditions:default": "echo '#define MODE 0' > $@",
}))
settings(name="settings")
cc_binary(name="generator", srcs=["main.cc", ":mode.h"],
          toolchains=[":settings"], features=["no_copts_tokenization"],
          copts=["-DCONFIG_$(MODE_NAME)", '-DNAME="two words"', "$(EXTRA_FLAGS)"],
          local_defines=["LEVEL=$(LEVEL)"], linkopts=["-lm -pthread"])
generate(name="generate", host=":generator", target=":generator", out="generated.txt")
genrule(name="paths", tools=[":generator"], toolchains=[":settings"], outs=["paths.txt"],
        cmd="echo $(MODE_FLAG) $(execpath :generator) $(rootpath :generator) $(rlocationpath :generator) > $@")`,
		"generate.bzl": `def _settings(ctx):
    return [platform_common.TemplateVariableInfo({
        "MODE_NAME": "$(COMPILATION_MODE)",
        "MODE_FLAG": "-DCONFIG_$(MODE_NAME)",
        "EXTRA_FLAGS": "-DLEFT=2 -DRIGHT=3",
        "LEVEL": "5",
    })]
settings = rule(implementation=_settings)
def _impl(ctx):
    host = ctx.executable.host
    target = ctx.executable.target
    ctx.actions.run(executable=host, inputs=[target], outputs=[ctx.outputs.out],
                    arguments=[ctx.outputs.out.path, host.path, host.short_path, target.path])
generate = rule(implementation=_impl, attrs={
    "host": attr.label(executable=True, cfg="exec"),
    "target": attr.label(executable=True, cfg="target"),
    "out": attr.output(),
})`,
		"main.cc": `#include <cstdio>
#include "mode.h"
static_assert(sizeof(NAME) == 10 && LEFT + RIGHT == LEVEL, "unexpected compiler arguments");
#if (MODE && !defined(CONFIG_opt)) || (!MODE && !defined(CONFIG_fastbuild))
#error Make variable does not match the configured header
#endif
#ifndef PRODUCT
#define PRODUCT 0
#endif
int main(int argc, char** argv) {
  FILE* out = fopen(argv[1], "w");
  fprintf(out, "%d %d %s %s %s\n", MODE, PRODUCT, argv[2], argv[3], argv[4]);
  return fclose(out);
}`,
	}
	for _, mode := range []string{"fastbuild", "opt"} {
		args := []string{"-c", mode, "--cxxopt=-DPRODUCT=42", "//:generator", "//:generate", "//:paths"}
		dir, ref := t.TempDir(), t.TempDir()
		writeWorkspace(t, dir, files)
		writeWorkspace(t, ref, files)
		root := s.bazel(t, ref, append([]string{"--dynamic_mode=off"}, args...)...)
		st := s.build(t, dir, cache, args...)
		if mode == "opt" && (st.Restored != 3 || st.Executed != 5) {
			t.Fatalf("expected only the exec header, object and binary to be reused: %+v", st)
		}
		p := project{name: "dual configuration", count: 8, src: "EXEC_FIXTURE"}
		compareProducts(t, p.products(t, root), p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

// A single expanded argument over Linux's exec limit must run as a script.
// $0 makes Bazel's choice of script path visible in the declared product.
func TestLargeGenrule(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE":         "",
		"bundle/suffix.bzl": `SUFFIX = "ijklmnop"`,
		"bundle/BUILD": `load(":suffix.bzl", "SUFFIX")
genrule(
    name = "first",
    outs = ["prefix.txt"],
    cmd = "printf %s " + ("abcdefgh" * 120000) + " > $@",
)
genrule(
    name = "build",
    srcs = [":first"],
    outs = ["index.txt"],
    cmd = "echo $$0 > $@; cat $< >> $@; printf %s " + (SUFFIX * 18000) + " >> $@",
)`,
	}
	ref := t.TempDir()
	writeWorkspace(t, ref, files)
	want := s.bazel(t, ref, "//bundle:build")
	// Both scripts ride in the same analysis graph, larger than 1 MiB.
	// Each worker starts without a local cache.
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	build := func(dir string) stats {
		return s.build(t, dir, t.TempDir(), "--remote-cache="+remote.URL, "--remote-upload", "//bundle:build")
	}
	for _, warm := range []bool{false, true} {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		st := build(dir)
		if st.Hit != warm || st.Executed+st.Restored != 4 || (warm && st.Restored != 4) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compare(t, want, dir, "bundle")
	}
	// A same-size change to the final script must not invalidate the first.
	original := files["bundle/suffix.bzl"]
	files["bundle/suffix.bzl"] = `SUFFIX = "qrstuvwx"`
	dir, ref := t.TempDir(), t.TempDir()
	writeWorkspace(t, dir, files)
	writeWorkspace(t, ref, files)
	if st := build(dir); st.Hit || st.Executed != 2 || st.Restored != 2 {
		t.Fatalf("expected only the changed script and its consumer to run: %+v", st)
	}
	compare(t, s.bazel(t, ref, "//bundle:build"), dir, "bundle")
	files["bundle/suffix.bzl"] = original
	dir = t.TempDir()
	writeWorkspace(t, dir, files)
	if st := build(dir); !st.Hit || st.Restored != 4 || st.Evaluations != 0 {
		t.Fatalf("original script graph lost after edit: %+v", st)
	}
	compare(t, want, dir, "bundle")
}

func TestStarlarkLocation(t *testing.T) {
	s := setup(t)
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"WORKSPACE": "",
		"lib/goidc/BUILD": `load("//:rules.bzl", "library")
library(name="goidc")`,
		"BUILD": "",
		"rules.bzl": `load(":helper.bzl", "get_file")
def _library(ctx):
    return get_file(struct())
library = rule(implementation=_library)`,
		"helper.bzl": `def get_file(value):
    return value.file`,
	})
	for _, step := range []struct{ edit, want string }{
		{"", "struct has no .file attribute (at helper.bzl:2:"},
		{`fail("broken import")`, "broken import (at helper.bzl:1:"},
	} {
		if step.edit != "" {
			writeWorkspace(t, dir, map[string]string{"helper.bzl": step.edit})
		}
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+t.TempDir(), "//lib/goidc:goidc")
		cmd.Dir = dir
		log, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(log), step.want) {
			t.Fatalf("expected %q: %v: %s", step.want, err, log)
		}
	}
}

func TestSharedMacros(t *testing.T) {
	s := setup(t)
	cache := t.TempDir()
	const build = `load("//defs:sub/rules.bzl", "bundle", "check")
bundle(name = "build")
`
	files := map[string]string{
		"WORKSPACE":       "",
		"defs/BUILD":      "",
		"defs/config.bzl": `HEADER = "first"`,
		"defs/sub/rules.bzl": `load(":config.bzl", "HEADER")
Info = provider(fields=["callback"])
def _check(ctx):
    if ctx.attr.dep and ctx.attr.dep[Info].callback != bundle:
        fail("different callback for the same .bzl module")
    return [Info(callback=bundle)]
check = rule(implementation=_check, attrs={"dep":attr.label()})

def bundle(name):
    native.genrule(
        name = name,
        srcs = native.glob(["data/**/*.txt"], exclude = ["**/omit.txt"]),
        outs = ["header", "merged"],
        cmd = "echo %s > $(@D)/header; cat $(SRCS) > $(@D)/merged" % HEADER,
    )
`,
		"bundles/a/BUILD":             build + `check(name="check", visibility=["//visibility:public"])`,
		"bundles/a/data/one.txt":      "one\n",
		"bundles/b/BUILD":             build + `check(name="check", dep="//bundles/a:check")`,
		"bundles/b/data/dir/two.txt":  "two\n",
		"bundles/b/data/dir/omit.txt": "ignored\n",
	}
	targets := []string{"//bundles/a:build", "//bundles/b:build", "//bundles/b:check"}
	for _, step := range []struct {
		path, contents string
		executed       int
		hit            bool
	}{
		{"", "", 2, false},
		{"bundles/a/data/dir/three.txt", "three\n", 1, false},
		{"bundles/a/data/dir/BUILD", "", 0, false},
		{"defs/config.bzl", `HEADER = "new"`, 2, false},
		{"defs/config.bzl", `HEADER = "first"`, 0, true},
		{"bundles/b/data/more.txt", "more\n", 1, false},
	} {
		if step.path != "" {
			files[step.path] = step.contents
		}
		ref, dir := t.TempDir(), t.TempDir()
		writeWorkspace(t, ref, files)
		writeWorkspace(t, dir, files)
		want := s.bazel(t, ref, targets...)
		st := s.build(t, dir, cache, targets...)
		compare(t, want, dir, "bundles")
		if st.Hit != step.hit || st.Executed != step.executed {
			t.Fatalf("after %q: unexpected reuse %+v", step.path, st)
		}
	}
	// Load the same file first through its new package, then through the
	// old label. A cached module must not hide the new package boundary.
	dir := t.TempDir()
	files["defs/sub/BUILD"] = ""
	files["defs/sub/config.bzl"] = files["defs/config.bzl"]
	files["bundles/a/BUILD"] = strings.Replace(build, "defs:sub/", "defs/sub:", 1)
	writeWorkspace(t, dir, files)
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cache, targets[0], targets[1])
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "crosses package boundary //defs/sub") {
		t.Fatalf("expected subpackage rejection: %v: %s", err, log)
	}
}

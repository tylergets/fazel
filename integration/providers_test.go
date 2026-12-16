package integration_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fazel/internal/cache"
)

// A provider carries a generated file across packages. The default output
// is inspected during analysis but must not be built as a side effect.
func TestProviderOutputs(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"lib/BUILD": `load(":rules.bzl", "library")
library(name="data", public="unused", private="used", visibility=["//visibility:public"])`,
		"lib/rules.bzl": `def _init(file):
    return {"inputs": depset([file])}
Files, _raw_files = provider(fields=["inputs"], init=_init)
def _library(ctx):
    ctx.actions.write(ctx.outputs.public, "unused")
    ctx.actions.write(ctx.outputs.private, "private\n")
    return [DefaultInfo(files=depset([ctx.outputs.public])), Files(ctx.outputs.private)]
library = rule(implementation=_library, attrs={"public": attr.output(), "private": attr.output()}, provides=[Files])

Inspected = provider(fields=["kind", "inputs"])
def _inspect(target, ctx):
    return [Inspected(kind=ctx.rule.kind, inputs=target[Files].inputs)]
inspect = aspect(implementation=_inspect, required_providers=[Files], provides=[Inspected])

def _consume(ctx):
    dep = ctx.attr.dep
    if Inspected in ctx.attr.plain or Inspected in ctx.attr.empty:
        fail("aspect leaked onto another edge")
    args = ctx.actions.args().add(ctx.outputs.out).add(dep.label.name)
    args.add(dep[Inspected].kind + ":" + dep[DefaultInfo].files.to_list()[0].basename)
    args.add_all(_raw_files(inputs=dep[Inspected].inputs).inputs)
    # Equal scalar fields, distinct nested data, and a repeated value.
    variants = [Inspected(kind=dep[Inspected].kind, inputs=(dep[Files].inputs, tag))
                for tag in ["public", "private", "public"]]
    args.add(str([v.inputs[1] for v in depset(variants).to_list()]))
    ctx.actions.run_shell(inputs=dep[Files].inputs, outputs=[ctx.outputs.out], arguments=[args],
        use_default_shell_env=True, command='echo "$2 $3 $5" > "$1"; cat "$4" >> "$1"')
consume = rule(implementation=_consume, attrs={
    "dep": attr.label(providers=[[Inspected], [Files]], aspects=[inspect]),
    "plain": attr.label(default="//lib:data"),
    "empty": attr.label(default="//:empty", aspects=[inspect]),
    "out": attr.output(),
})`,
		"BUILD": `load("//lib:rules.bzl", "consume")
consume(name="result", dep="//lib:data", out="out")
filegroup(name="empty")
consume(name="invalid", dep=":empty", out="bad")`,
	}
	dir, ref, cache := t.TempDir(), t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	p := project{name: "provider inputs", count: 2}
	want := p.products(t, s.bazel(t, ref, "//:result"))
	s.build(t, dir, cache, "//:result")
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cache, "//:invalid")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "lacks required provider") {
		t.Fatalf("expected missing provider rejection: %v %s", err, log)
	}
}

// Gazelle generates repo-wide metadata. The empty list on the metadata
// producer itself prevents a self-edge, and must also be visible on ctx.files.
func TestPackageMetadata(t *testing.T) {
	s := setup(t)
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir, local, root := t.TempDir(), t.TempDir(), t.TempDir()
		attr := "applicable_licenses"
		if version != "" {
			attr = "package_metadata"
		}
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `module(name="demo")
bazel_dep(name="platforms",version="1.1.0")`,
			"report.bzl": `def _impl(ctx):
    attr = "package_metadata" if hasattr(ctx.attr, "package_metadata") else "applicable_licenses"
    names = [dep.label.name for dep in getattr(ctx.attr, attr)]
    paths = [f.path for f in getattr(ctx.files, attr)]
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.write(out, "\n".join([attr] + names + paths))
    return [DefaultInfo(files=depset([out]))]
report = rule(implementation=_impl)`,
			"BUILD": fmt.Sprintf(`load(":report.bzl", "report")
report(name="a", %s=[], visibility=["//visibility:public"])
report(name="b", %s=[], visibility=["//visibility:public"])`, attr, attr),
			"lib/BUILD": `load("//:report.bzl", "report")
report(name="inherited")`,
			"other/BUILD": fmt.Sprintf(`load("//:report.bzl", "report")
package(default_%s=["//:b"])
report(name="package_default")
report(name="empty", %s=[])`, attr, attr),
		})
		p := project{name: "metadata", count: 3, targets: []string{"//lib:inherited", "//other:package_default", "//other:empty"}}
		for _, name := range []string{"", "a", "b"} {
			if name != "" {
				writeWorkspace(t, dir, map[string]string{"REPO.bazel": fmt.Sprintf(`repo(default_%s=["//:%s"])`, attr, name)})
			}
			if version == "" {
				flags := []string{"--enable_bzlmod", "--registry=file://" + os.Getenv("BAZEL_REGISTRY")}
				run(t, dir, "bazel", bazelArgs(root, true, append(flags, p.targets...)...)...)
			} else {
				run(t, dir, os.Getenv("BAZEL_9"), bazel9Args(root, "build", p.targets...)...)
			}
			want := p.products(t, filepath.Join(dir, "bazel-bin"))
			st := s.build(t, dir, local, p.targets...)
			if st.Hit || name != "" && (st.Restored != 2 || st.Executed != 1) {
				t.Fatalf("version=%q default=%q: %+v", version, name, st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		}
	}
}

// Upstream's aspect walks overlapping filegroup closures and sorts both
// LicenseInfo and LicensedTargetInfo by Label before writing the report.
func licenseWorkspace(t testing.TB, count int) project {
	t.Helper()
	p := project{"rules_license 1.0.0", "MODULE_LICENSE_SRC", []string{"//:manifest"}, 1}
	dir := t.TempDir()
	t.Setenv(p.src, dir)
	attr := "package_metadata"
	if os.Getenv("USE_BAZEL_VERSION") != "9.3.3" {
		attr = "applicable_licenses"
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="inventory")
bazel_dep(name="platforms", version="1.1.0")
bazel_dep(name="rules_license", version="1.0.0")`,
		"LICENSE": "Example project\n",
		"BUILD": fmt.Sprintf(`load("@rules_license//rules:license.bzl", "license")
load("@rules_license//sample_reports:licenses_used.bzl", "licenses_used")
N = %d
[license(name="notice%%d" %% i, license_kinds=["@rules_license//licenses/spdx:MIT"],
         package_name="pkg%%d" %% i) for i in range(N)]
[filegroup(name="pkg%%d" %% i, %s=[":notice%%d" %% i],
           srcs=[":pkg%%d" %% ((i-1)//2)] if i else []) for i in range(N)]
filegroup(name="bundle", srcs=[":pkg%%d" %% i for i in range(N//2, N)] + ["//lib:api"])
licenses_used(name="manifest", deps=[":bundle"])`, count, attr),
		"lib/BUILD": fmt.Sprintf(`package(default_%s=["//:notice0"])
filegroup(name="api", srcs=[":excluded", "//lib/sub:impl"], visibility=["//visibility:public"])
filegroup(name="excluded", %s=[])`, attr, attr),
		"lib/sub/BUILD": fmt.Sprintf(`filegroup(name="impl", %s=["//:notice1"], visibility=["//visibility:public"])`, attr),
	})
	return p
}

func TestLicenseReport(t *testing.T) {
	s := setup(t)
	for _, version := range []string{"7.6.0", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		p := licenseWorkspace(t, 31)
		ref := p.checkout(t)
		if version == "7.6.0" {
			flags := append(moduleFlags(), "--noenable_workspace", "//:manifest")
			run(t, ref, "bazel", bazelArgs(t.TempDir(), true, flags...)...)
		} else {
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
		}
		want := p.products(t, filepath.Join(ref, "bazel-bin"))
		s.checkProjectCaches(t, p, want)
	}
}

func BenchmarkLicenseAnalysis(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := licenseWorkspace(b, 4095)
	ref := p.checkout(b)
	run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", p.targets...)...)
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	samples := buildSamples{}
	benchmarkAnalysis(b, s, func(tool suite, _ int) int64 {
		dir, disk := p.checkout(b), b.TempDir()
		start := time.Now()
		st := tool.build(b, dir, disk, "--repository_disable_download", "//:manifest")
		wall := time.Since(start)
		if st.Hit || st.Executed != 1 || st.Restored != 0 {
			b.Fatalf("expected a cold license report: %+v", st)
		}
		compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
		name := "fazel"
		if tool.binary != s.binary {
			name = "baseline"
		}
		samples.record(b, name, wall, st, len(want))
		return st.Analysis
	})
	samples.report(b)
}

func BenchmarkLicenseWarm(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := licenseWorkspace(b, 4095)
	ref := p.checkout(b)
	run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", p.targets...)...)
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	s.benchmarkEdits(b, p, want, 0, func(string, int) {})
}

func editLicense(t testing.TB, dir string) {
	editArchiveSource(t, filepath.Join(dir, "lib/sub/BUILD"), "//:notice1", "//:notice2")
}

func licenseDigestWorkspace(t testing.TB, count int) project {
	t.Helper()
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := licenseWorkspace(t, count)
	editArchiveSource(t, filepath.Join(os.Getenv(p.src), "BUILD"), `licenses_used(name="manifest", deps=[":bundle"])`,
		`licenses_used(name="manifest", deps=[":bundle"])
genrule(name="digest", srcs=[":manifest"], outs=["manifest.sha256"], cmd="sha256sum < $< > $@")`)
	p.targets, p.count = []string{"//:digest"}, 2
	return p
}

// A cache with a 1 MiB entry limit can serve the graph and checksum,
// but the worker has to reconstruct the missing JSON from the graph.
func TestLicenseReportEviction(t *testing.T) {
	s := setup(t)
	p := licenseDigestWorkspace(t, 2047)
	ref := p.checkout(t)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	handler := cache.Store{Dir: t.TempDir()}.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.ContentLength > 1<<20 {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	remote := "--remote-cache=" + server.URL
	s.build(t, p.checkout(t), t.TempDir(), remote, "--remote-upload", "//:digest")
	dir, disk := p.checkout(t), t.TempDir()
	st := s.build(t, dir, disk, remote, "//:digest")
	if !st.Hit || st.Evaluations != 0 || st.Executed != 1 || st.Restored != 1 {
		t.Fatalf("expected just the missing report to run: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	if st := s.build(t, dir, disk, "//:digest"); !st.Hit || st.Restored != 2 {
		t.Fatalf("offline reuse after recovery: %+v", st)
	}
}

func BenchmarkLicenses(b *testing.B) {
	p := licenseDigestWorkspace(b, 4095)
	benchmarkProjects(b, []project{p}, `- Reproduce with `+"`./scripts/benchmark.sh --licenses 3`"+`. The upstream
  licenses_used macro and gather_licenses_info aspect collect 4,095 MIT
  notices from overlapping filegroup closures. Two more targets reuse
  notices, one via a package default. A third opts out.
- Compare the complete JSON and its SHA-256 file after every build.
  Bazel writes JSON internally and caches the checksum action on disk
  or HTTP. Fazel caches both. Changing a nested BUILD file to select a
  different license requires reanalysis and changes both outputs.
- Eight jobs, offline inputs and alternating tool order. Bazel 9.3.3 runs
  in batch mode with installation extraction excluded. The HTTP workers
  start with empty local caches. Checkout and comparison are untimed.
`)
}

// A filegroup requests only a named output; its contents depend on the
// selected toolchain and the order and values of configured dictionary keys.
func TestConfiguredOutputGroup(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	// Use the same pinned transitive toolchains as the rules_js workspace.
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"MODULE.bazel":    string(module) + "\n" + `register_toolchains("//tools/...", "//:fallback")`,
		"tools/opt/BUILD": `toolchain(name = "optimized", toolchain_type = "//:compat", toolchain = "//:fast", target_settings = ["//:opt"])`,
		"tools/BUILD":     `genrule(name = "tag", outs = ["tag.txt"], cmd = "echo $(COMPILATION_MODE) > $@")`,
		"tools/tag.bzl": `Tag = provider(fields = ["value"])
def _tag(target, ctx):
    return [Tag(value = ctx.toolchains["//:type"].mode + ":" + ctx.file._tag.path)]
tag = aspect(
    implementation = _tag,
    attrs = {"_tag": attr.label(default = Label(":tag"), allow_single_file = True, cfg = "exec")},
    toolchains = ["//:type"],
)`,
		"defs.bzl": `load("//tools:tag.bzl", "Tag", "tag")
def _impl(ctx):
    return [platform_common.ToolchainInfo(mode = ctx.label.name)]
tool = rule(implementation = _impl)

def _manifest(ctx):
    out = ctx.actions.declare_file("manifest.txt")
    unused = ctx.actions.declare_file("unused")
    entries = [dep.label.name + "=" + alias + ":" + dep[Tag].value for dep, alias in ctx.attr.deps.items()]
    entries.extend([alias + "=" + dep[platform_common.ToolchainInfo].mode for alias, dep in ctx.attr.tools.items()])
    direct = ctx.attr.tool[platform_common.ToolchainInfo]
    args = ctx.actions.args().set_param_file_format("multiline")
    args.add(ctx.attr.exec_properties["Pool"] + ":" + direct.mode + ":" + ctx.toolchains["//:type"].mode + ":" + ",".join(entries))
    args.add_all([ctx.label, Label("@libtools//lib:utils.bzl"), Label("@@hidden+//:x")])
    ctx.actions.write(out, args)
    ctx.actions.write(unused, "not requested")
    groups = OutputGroupInfo(index = depset([out]), docs = [])
    if type(groups) != "OutputGroupInfo" or len(groups) != 2 or list(groups) != ["docs", "index"]:
        fail("unexpected output groups", groups)
    if "docs" not in groups or "missing" in groups or groups["index"].to_list() != [out]:
        fail("incorrect group lookup", groups)
    return [DefaultInfo(files = depset([unused])), groups]
manifest = rule(implementation = _manifest, attrs = {
    "deps": attr.label_keyed_string_dict(aspects = [tag]),
    "tools": attr.string_keyed_label_dict(providers = [platform_common.ToolchainInfo]),
    "tool": attr.label(default = ":fast", providers = [platform_common.ToolchainInfo]),
}, toolchains = [config_common.toolchain_type("//:compat", mandatory = False)])

def export_index():
    native.filegroup(name = "index", srcs = [Label("//:manifest")], output_group = "index")`,
		"BUILD": `load(":defs.bzl", "export_index", "manifest", "tool")
package(default_visibility = ["//visibility:public"])
toolchain_type(name = "type")
alias(name = "compat", actual = ":type")
tool(name = "fast")
tool(name = "normal")
config_setting(name = "opt", values = {"compilation_mode": "opt"})
toolchain(name = "fallback", toolchain_type = ":type", toolchain = ":normal")
constraint_setting(name = "flavor", default_constraint_value = ":base")
constraint_value(name = "base", constraint_setting = ":flavor")
filegroup(name = "first")
filegroup(name = "second")
manifest(name = "manifest", exec_properties = {"Pool": "linux"},
    tools = {"primary": ":normal", "alternate": ":fast"},
    deps = {":second": "b"} | select({":base": {":first": "a"}, "//conditions:default": {}}))
export_index()`,
	}
	local := t.TempDir()
	for _, mode := range []string{"fastbuild", "opt"} {
		dir, ref := vitestSDKProject.checkout(t), vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, files)
		writeWorkspace(t, ref, files)
		args := []string{"--compilation_mode=" + mode, "//:index"}
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", args...)...)
		s.build(t, dir, local, args...)
		p := project{name: "named output group", count: 1}
		compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
		if mode == "fastbuild" {
			// Adding a package changes registration without editing any
			// existing analysis input. The fallback must stop winning.
			extra := map[string]string{"tools/early/nested/BUILD": `toolchain(name = "new", toolchain_type = "//:type", toolchain = "//:fast")`}
			writeWorkspace(t, dir, extra)
			writeWorkspace(t, ref, extra)
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", args...)...)
			if st := s.build(t, dir, local, args...); st.Hit || st.Executed != 1 {
				t.Fatalf("new registered toolchain: %+v", st)
			}
			compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
		}
	}
}

// The same aspect can see a different set of advertised providers on two
// edges to the same configured target. Explicit requirements follow it
// across edges that the required aspect would not select on its own.
func TestAspectDependencies(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	files := map[string]string{
		"BUILD": `load(":inspect.bzl", "lib", "report")
genrule(name = "tool", outs = ["tool.sh"], executable = True, cmd = "touch $@")
lib(name = "leaf")
lib(name = "middle", deps = [":leaf"])
lib(name = "root", deps = [":middle"], extra = [":leaf"])
report(name = "report", full = ":root", partial = ":root", plain = ":root")`,
		"inspect.bzl": `Sources = provider()
Index = provider()
Summary = provider()
def _lib(ctx):
    if hasattr(ctx.file, "tool"):
        fail("executable-only label exposed as a single file")
    return [OutputGroupInfo(inputs = [ctx.file.src])]
lib = rule(implementation = _lib, attrs = {
    "src": attr.label(default = ":inspect.bzl", allow_single_file = True),
    "opt": attr.label(allow_single_file = True),
    "tool": attr.label(default = ":tool", executable = True, cfg = "exec"),
    "deps": attr.label_list(),
    "extra": attr.label_list(),
})
def _sources(target, ctx):
    check = ctx.actions.declare_file(ctx.label.name + ".validation")
    ctx.actions.run_shell(outputs = [check], arguments = [check.path, ctx.label.name],
        command = """printf '%s' "$2" > "$1" """, exec_group = "validate")
    return [
        Sources(names = depset([ctx.label.name], transitive = [d[Sources].names for d in ctx.rule.attr.deps])),
        OutputGroupInfo(inputs = [ctx.file._config], _validation = [check]),
    ]
sources = aspect(implementation = _sources, attr_aspects = ["deps"],
    exec_groups = {"validate": exec_group()},
    attrs = {"_config": attr.label(default = ":BUILD", allow_single_file = True)})
def _index(target, ctx):
    config = [
        ctx.rule.attr._config.label.name, ctx.rule.file._config.path, ctx.rule.file.src.path,
        ctx.rule.file.opt, ctx.rule.executable.tool.basename, hasattr(ctx.rule.file, "tool"),
    ]
    return [Index(names = target[Sources].names.to_list(), config = str(config))]
index = aspect(implementation = _index, requires = [sources], attr_aspects = ["extra"], provides = [Index])
def _summary(target, ctx):
    edges = [(d.label.name, Sources in d, Index in d, Summary in d) for d in ctx.rule.attr.deps + ctx.rule.attr.extra]
    return [Summary(text = str([Sources in target, target[Index].names if Index in target else [], edges]))]
summary = aspect(implementation = _summary, required_aspect_providers = [[Index]], attr_aspects = ["deps"])
def _report(ctx):
    full = ctx.attr.full
    out = ctx.actions.declare_file("report.txt")
    ctx.actions.write(out, "\n".join([
        full[Summary].text, ctx.attr.partial[Summary].text, full[Index].config,
        str([f.path for f in full[OutputGroupInfo].inputs.to_list()]),
        str([Sources in ctx.attr.plain, Index in ctx.attr.partial, Summary in ctx.attr.plain]),
    ]))
    return [DefaultInfo(files = depset([out]))]
report = rule(implementation = _report, attrs = {
    "full": attr.label(aspects = [sources, index, summary]),
    "partial": attr.label(aspects = [summary]),
    "plain": attr.label(),
})`,
	}
	p := project{name: "stacked aspects", count: 2}
	ref, dir := venvProject.checkout(t), venvProject.checkout(t)
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	args := []string{"--repository_disable_download", "//:report"}
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", args...)...)
	s.build(t, dir, t.TempDir(), args...)
	compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
}

func TestGeneratingRuleAspects(t *testing.T) {
	s := setup(t)
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"MODULE.bazel": string(module) + `
bazel_dep(name="rules_img", version="0.3.28")
bazel_dep(name="bazel_features", version="1.55.0")`,
		"tools/oci/runfiles_group_test/BUILD": `load(":inspect.bzl", "report")
genrule(name="prepare", srcs=["input"], outs=["prepared"], cmd="exit 1")
genrule(name="gen", srcs=[":prepared"], outs=["a", "b"], cmd="exit 1")
alias(name="also_a", actual=":a")
filegroup(name="group", srcs=[":a"])
report(name="report", deps=[":a", ":b", ":also_a", ":gen", ":group", "input"], metadata=[":b", ":group"])`,
		"tools/oci/runfiles_group_test/input": "metadata only\n",
		"tools/oci/runfiles_group_test/inspect.bzl": `load("@rules_img//img/private/automatic_referrers:aspects.bzl", "metadata_aspect")
load("@rules_img//img/private/supply_chain_tools/gather_metadata:providers.bzl", "TransitiveMetadataInfo")
Visited = provider()
Plain = provider()
Summary = provider()
def _select(ctx):
    if ctx.rule.qualified_kind.rule_name == "filegroup" and ctx.rule.attr.srcs.value[0].name == "a":
        return ["srcs"]
    return []
def _visit(target, ctx):
    edges = [d[Visited].owner for d in ctx.rule.attr.srcs if Visited in d]
    return [Visited(owner=target.label.name, edges=edges, files=sorted([f.basename for f in target.files.to_list()]))]
visit = aspect(implementation=_visit, attr_aspects=_select, apply_to_generating_rules=True)
def _summarize(target, ctx):
    return [Summary(owner=target[Visited].owner, edges=[d[Visited].owner for d in ctx.rule.attr.srcs if Visited in d])]
summarize = aspect(implementation=_summarize, requires=[visit], apply_to_generating_rules=True)
def _plain(target, ctx):
    return [Plain()]
plain = aspect(implementation=_plain, apply_to_generating_rules=False)
def _impl(ctx):
    lines = []
    for d in ctx.attr.deps:
        info = d[Visited] if Visited in d else None
        summary = d[Summary] if Summary in d else None
        lines.append(str((d.label.name, sorted([f.basename for f in d.files.to_list()]),
                          Plain in d, info.owner if info else None, info.edges if info else [], info.files if info else [],
                          summary.owner if summary else None, summary.edges if summary else [])))
    lines.append(str([(d.label.name, TransitiveMetadataInfo in d, Visited in d) for d in ctx.attr.metadata]))
    out = ctx.actions.declare_file("report.txt")
    ctx.actions.write(out, "\n".join(lines))
    return [DefaultInfo(files=depset([out]))]
report = rule(implementation=_impl, attrs={
    "deps": attr.label_list(allow_files=True, aspects=[summarize, plain]),
    "metadata": attr.label_list(allow_files=True, aspects=[metadata_aspect]),
})`,
	}
	const target = "//tools/oci/runfiles_group_test:report"
	ref := t.TempDir()
	writeWorkspace(t, ref, files)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", target)...)
	p := project{name: "rules_img metadata aspects", count: 1}
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	for _, version := range []string{"9.3.3", ""} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		s.build(t, dir, t.TempDir(), "--repository_disable_download", target)
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

var venvProject = project{"rules_venv 0.40.0", "VENV_SRC", []string{"//python/mypy/index"}, 3}

func editVenv(t testing.TB, dir string) {
	t.Helper()
	editArchiveSource(t, filepath.Join(dir, "python/mypy/private/mypy_modules.py"),
		`SITE_PACKAGES = "site-packages"`, `SITE_PACKAGES = "dist-packages"`)
}

// Upstream rules_venv builds a diamond through mypy_modules. Its source
// aspect excludes generated Python from linting, while PyInfo includes it.
func TestVenvSources(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := venvProject
	p.targets = p.buildArgs()
	oracle, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		t.Helper()
		run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(root, "build", p.targets...)...)
		return p.products(t, filepath.Join(oracle, "bazel-bin"))
	}
	dir, local, _ := s.checkProjectCaches(t, p, build())
	editVenv(t, oracle)
	editVenv(t, dir)
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 1 || st.Restored != 2 {
		t.Fatalf("shared module edit: %+v", st)
	}
	compareProducts(t, build(), p.products(t, filepath.Join(dir, "fazel-bin")))
	// One valid .py source cannot make a second, invalid label acceptable.
	writeWorkspace(t, dir, map[string]string{
		"worker/BUILD": `load("//python:defs.bzl", "py_library")
py_library(name = "worker", srcs = ["worker.py", "notes.txt"])`,
		"worker/notes.txt": "not a Python source\n",
	})
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "--repository_disable_download", "//worker")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "notes.txt requires a file matching [.py]") {
		t.Fatalf("expected rules_venv source rejection: %v %s", err, log)
	}
}

func BenchmarkVenv(b *testing.B) {
	benchmarkProjects(b, []project{venvProject}, `- Reproduce with `+"`./scripts/benchmark.sh --venv 3`"+`. Nix extracts the
  Python packages of rules_venv 0.40.0, including its original mypy_cache,
  mypy_paths and shared mypy_modules targets. The [consumer](../integration/venv)
  uses rules_python 2.5.2's PyInfo and rules_venv's target_sources_aspect.
- The products are a generated Python module, a lint and import index and
  checksums of the transitive sources. This measures analysis and indexing,
  not execution of mypy or installation of a Python environment.
- Both tools use eight jobs, offline dependencies and independent disk and
  loopback HTTP caches. Bazel 9.3.3 runs in batch mode with local execution
  and a pre-extracted installation. Bazel writes the index internally and
  caches the two shell actions. Fazel caches all three actions.
- Same checkout and the shared module edit reuse the cold checkout. Fresh
  checkout uses the warm disk cache. Fresh worker starts with an empty disk
  cache. Editing mypy_modules.py reruns only the checksum action. Tool order
  alternates. Workspace setup, cache seeding and product checks are untimed.
`)
}

const layers, width = 128, 16

// Each layer consumes the previous layer through overlapping diamonds.
func layeredWorkspace(b *testing.B) string {
	b.Helper()
	dir := generatorProject.checkout(b)
	files := map[string]string{}
	for i := range layers {
		pkg := fmt.Sprintf("layer%03d", i)
		var build strings.Builder
		build.WriteString(`load("//depsets:foo.bzl", "foo_library")
package(default_visibility = ["//visibility:public"])
`)
		for j := range width {
			deps := ""
			if i > 0 {
				deps = fmt.Sprintf(`"//layer%03d:n%d", "//layer%03d:n%d"`, i-1, j, i-1, (j+1)%width)
			}
			fmt.Fprintf(&build, "foo_library(name=\"n%d\",srcs=[\"%d.foo\"],deps=[%s])\n", j, j, deps)
			files[fmt.Sprintf("%s/%d.foo", pkg, j)] = fmt.Sprintf("%d:%d\n", i, j)
		}
		if i == layers-1 {
			fmt.Fprintf(&build, `foo_library(name="all_files", srcs=[], deps=[":n%%d" %% i for i in range(%d)])
genrule(name="bundle", srcs=[":all_files"], outs=["bundle.txt"], cmd="cat $(SRCS) > $@")`, width)
		}
		files[pkg+"/BUILD"] = build.String()
	}
	writeWorkspace(b, dir, files)
	return dir
}

// Request only the terminal library to isolate analysis from the cat action.
// Each invocation uses a fresh cache. Alternate the order of paired samples.
func BenchmarkProviderAnalysis(b *testing.B) {
	dir := layeredWorkspace(b)
	benchmarkAnalysis(b, setup(b), func(s suite, _ int) int64 {
		st := s.build(b, dir, b.TempDir(), fmt.Sprintf("//layer%03d:all_files", layers-1))
		if st.Hit || st.Evaluations != layers || st.Restored+st.Executed != 0 {
			b.Fatalf("expected cold analysis of %d packages: %+v", layers, st)
		}
		return st.Analysis
	})
}

func benchmarkAnalysis(b *testing.B, current suite, measure func(suite, int) int64) {
	tools := []suite{current}
	if baseline := os.Getenv("FAZEL_BENCHMARK_BASELINE"); baseline != "" {
		tools = append(tools, suite{binary: baseline})
	}
	times := map[string][]int64{}
	sample := 0
	for b.Loop() {
		for _, s := range tools {
			times[s.binary] = append(times[s.binary], measure(s, sample))
			sample++
		}
		slices.Reverse(tools)
	}
	for tool, samples := range times {
		slices.Sort(samples)
		unit := "analysis-ms"
		if tool != current.binary {
			unit = "baseline-ms"
		}
		b.ReportMetric(float64(samples[(len(samples)-1)/2]+samples[len(samples)/2])/2000, unit)
	}
}

func BenchmarkProviders(b *testing.B) {
	b.Setenv("MODULE_LAYERS_SRC", layeredWorkspace(b))
	layersProject := project{"2,048 layered libraries", "MODULE_LAYERS_SRC", []string{fmt.Sprintf("//layer%03d:bundle", layers-1)}, 1}
	benchmarkProjects(b, []project{providersProject, layersProject}, `- The unmodified rules workspace at bazelbuild/examples b3cd192 uses
  rules_python 0.25.0 from the offline registry. Its Python compiler reads
  seven source files through a diamond. We compare the exec launcher, its
  concatenated output and the two sums from the provider examples. Bazel
  handles the launcher and sums internally. Fazel restores all four actions.
- The synthetic graph adds 128 packages of 16 libraries to a separate copy
  of that workspace. Each library uses the original depsets/foo.bzl rule.
  Each layer after the first depends on overlapping pairs in the previous
  layer. A genrule concatenates all 2,048 sources in depset order.
`)
}

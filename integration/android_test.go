package integration_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Load the real library declarations while building just the Android
// manifest generation step, which does not require the Android SDK.
func androidWorkspace(t testing.TB, count int) project {
	t.Helper()
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := project{"rules_android 0.7.1", "MODULE_ANDROID_SRC", []string{"//app:index"}, count + 1}
	dir := t.TempDir()
	t.Setenv(p.src, dir)
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel":                  string(module) + `bazel_dep(name = "rules_android", version = "0.7.1")`,
		"app/res/values-fr/strings.xml": `<resources/>`,
		"app/manifest.bzl": `load("@rules_android//rules:resources.bzl", "resources")

def _outputs(name, _variant):
    return {"manifest": "%{name}/" + _variant + "/AndroidManifest.xml"}

def _impl(ctx):
    roots = [android_common.resource_source_directory(f) for f in ctx.files.resources]
    if roots != ["app/res", "app/generated/res"]:
        fail("unexpected resource roots", roots)
    values = resources.process_manifest_values(ctx, ctx.attr.values, min_sdk_floor = 23)
    resources.generate_dummy_manifest(
        ctx,
        out_manifest = ctx.outputs.manifest,
        java_package = values["applicationId"],
        min_sdk_version = int(values["minSdkVersion"]),
    )

_manifest = rule(
    implementation = _impl,
    outputs = _outputs,
    attrs = {
        "_variant": attr.string(default = "default"),
        "values": attr.string_dict(),
        "resources": attr.label_list(allow_files = True),
    },
)

def manifest(name, variant, **kwargs):
    kwargs["$variant"] = variant
    _manifest(name = name, **kwargs)`,
		"app/BUILD": fmt.Sprintf(`load("@rules_android//rules/android_library:rule.bzl", "android_library_macro")
load(":manifest.bzl", "manifest")
N = %d
genrule(name = "icon", outs = ["generated/res/drawable-mdpi/icon.png"], cmd = "touch $@")
RES = ["res/values-fr/strings.xml", ":icon"]
[manifest(name = "feature%%d" %% i, variant = "release", resources = RES,
          values = {"applicationId": "com.example.feature%%d" %% i,
                    "minSdkVersion": "32" if i == 0 else "19"}) for i in range(N)]
MANIFESTS = ["feature%%d/release/AndroidManifest.xml" %% i for i in range(N)]
[android_library_macro(name = "lib%%d" %% i, manifest = MANIFESTS[i],
                       resource_files = RES) for i in range(N)]
genrule(name = "index", srcs = MANIFESTS, outs = ["manifests.sha256"], cmd = "sha256sum $(SRCS) > $@")`, count),
	})
	return p
}

func editAndroid(t testing.TB, dir string) {
	editArchiveSource(t, filepath.Join(dir, "app/BUILD"), `"32" if`, `"34" if`)
}

// The upstream resource tests inspect actions without building the SDK.
// Deliberately use an unavailable packager: only the report should execute.
func TestActionInspection(t *testing.T) {
	s := setup(t)
	p := androidWorkspace(t, 1)
	p.targets, p.count = []string{"//inspect:report"}, 1
	writeWorkspace(t, os.Getenv(p.src), map[string]string{
		"inspect/BUILD": `load(":actions.bzl", "package_resources", "inspect")
package_resources(name = "resources", template = "values.in")
inspect(name = "report", dep = ":resources")`,
		"inspect/values.in": `<string name="title">@TITLE@</string>`,
		"inspect/actions.bzl": `load("@rules_android//test/utils:asserts.bzl", "asserts")

def _package(ctx):
    values = ctx.actions.declare_file("values.xml")
    ctx.actions.expand_template(template = ctx.file.template, output = values, substitutions = {"@TITLE@": "Fazel"})
    before = ctx.created_actions()
    manifest = ctx.actions.declare_file("manifest")
    ctx.actions.write(manifest, "example")
    apk = ctx.actions.declare_file("resources.ap_")
    symbols = ctx.actions.declare_file("R.txt")
    args = ctx.actions.args()
    args.add("--manifest", manifest)
    args.use_param_file("@%s", use_always = True)
    ctx.actions.run(
        executable = "unavailable-packager",
        inputs = [manifest, values],
        outputs = [apk, symbols],
        mnemonic = "AndroidPackage",
        arguments = ["link", args, "--auto-add-overlay"],
        env = {"LANG": "C"},
    )
    args.add("too late")
    if len(before.by_file) != 1 or len(ctx.created_actions().by_file) != 4:
        fail("expected independent snapshots")
    return [DefaultInfo(files = depset([apk, symbols]))]

package_resources = rule(implementation = _package, attrs = {
    "template": attr.label(allow_single_file = True),
}, _skylark_testable = True)

def _inspect(ctx):
    if ctx.created_actions() != None:
        fail("inspection must be opt-in")
    dep = ctx.attr.dep
    info = dep[Actions]
    asserts.actions.check_actions({"AndroidPackage": ["link", "--manifest", "/manifest", "--auto-add-overlay"]}, info)
    apk, symbols = dep.files.to_list()
    action = info.by_file[apk]
    if action != info.by_file[symbols] or len(dep.actions) != 3:
        fail("grouped outputs should have one producer")
    lines = [str([v.mnemonic for v in dep.actions]), type(action), str(action.argv), str(len(action.args)), str(action.env)]
    lines.append(str([f.short_path for f in action.outputs.to_list()]))
    for f in action.inputs.to_list():
        producer = info.by_file[f]
        lines.extend([f.short_path, producer.content, str(producer.substitutions)])
    ctx.actions.write(ctx.outputs.out, "\n".join(lines))

inspect = rule(implementation = _inspect, attrs = {"dep": attr.label()}, outputs = {"out": "%{name}.txt"})`,
	})
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", p.targets...)...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	dir, disk, _ := s.checkProjectCaches(t, p, want)
	for _, d := range []string{dir, ref} {
		editArchiveSource(t, filepath.Join(d, "inspect/values.in"), "title", "label")
	}
	edited := build()
	if edited["inspect/report.txt"] == want["inspect/report.txt"] {
		t.Fatal("template edit did not affect inspection")
	}
	if st := s.build(t, dir, disk, p.buildArgs()...); st.Hit || st.Executed != 1 {
		t.Fatalf("inspected template edit: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

func TestAndroidManifests(t *testing.T) {
	s := setup(t)
	p := androidWorkspace(t, 4)
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", p.targets...)...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	dir, disk, _ := s.checkProjectCaches(t, p, want)
	editAndroid(t, dir)
	editAndroid(t, ref)
	edited := build()
	if want["app/manifests.sha256"] == edited["app/manifests.sha256"] {
		t.Fatal("SDK edit did not change the manifest index")
	}
	if st := s.build(t, dir, disk, p.buildArgs()...); st.Hit || st.Executed != 2 || st.Restored != p.actions()-2 {
		t.Fatalf("SDK edit: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))

	// A collision shows the unrequested library's upstream _outputs
	// callback received $defined_local_resources during package loading.
	for _, program := range []string{s.binary, os.Getenv("BAZEL_9")} {
		workspace := p.checkout(t)
		const symbols = "lib0_symbols/R.txt"
		editArchiveSource(t, filepath.Join(workspace, "app/BUILD"), `outs = ["manifests.sha256"]`, `outs = ["`+symbols+`"]`)
		args := append([]string{"build", "--cache-dir=" + disk}, p.buildArgs()...)
		if program != s.binary {
			args = bazel9Args(root, "build", p.targets...)
		}
		cmd := exec.CommandContext(t.Context(), program, args...)
		cmd.Dir = workspace
		if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte(symbols)) {
			t.Fatalf("expected resource output conflict: %v: %s", err, out)
		}
	}
}

func BenchmarkAndroid(b *testing.B) {
	benchmarkProjects(b, []project{androidWorkspace(b, 256)}, `- Reproduce with `+"`./scripts/benchmark.sh --android 3`"+`.
- Each of 256 features uses upstream `+"`resources.process_manifest_values`"+` and
  `+"`resources.generate_dummy_manifest`"+` from rules_android 0.7.1. Bazel writes XML
  internally and caches the checksum spawn on disk and HTTP.
- Loading the package also declares 256 Android libraries. The benchmark
  stops before SDK compilation, resource packaging or dexing.
- Eight jobs, alternating tool order, batch Bazel 9.3.3 with its installation
  already extracted. Checkout and verification are untimed. Changing one
  minimum SDK version reruns one manifest write and the checksum.
`)
}

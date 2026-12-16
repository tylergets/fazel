package integration_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

var imageProject = project{"rules_img 0.3.28 OCI images", "OCI_IMAGES_SRC", []string{
	"//maestro/otel_collector:image", "//tools/oci/hermetic_python:image",
	"//maestro/otel_collector:tarball", "//tools/oci/hermetic_python:tarball",
}, 17}

var imageIndexProject = project{"rules_img 0.3.28 OCI index", imageProject.src, []string{
	"//multi:image", "//multi:tarball", "//multi:layout",
}, 30}

var pyImageProject = project{"rules_python 2.5.2 + rules_img 0.3.28", imageProject.src, []string{
	"//tools/oci/hermetic_python:image", "//tools/oci/hermetic_python:tarball", "//tools/oci/hermetic_python:layout",
}, 21}

var jammyProject = project{"rules_distroless 0.9.4 + rules_img 0.3.28", "JAMMY_SRC", []string{
	"//:control", "//:image", "//:tarball",
}, 9}

var hermeticImageProject = project{"CPython 3.15.2 + rules_img 0.3.28", imageProject.src, []string{
	"//tools/oci/hermetic_python:jammy",
	"//tools/oci/hermetic_python:image", "//tools/oci/hermetic_python:tarball",
}, 18}

var goImageProject = project{"rules_go 0.65.0 + rules_img 0.3.28", goGenerator.src, []string{
	"//maestro/otel_collector:image", "//maestro/otel_collector:tarball", "//maestro/otel_collector:layout",
}, 802}

func goImageWorkspace(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": "module(name=\"demo\")\n" + goGeneratorModule(t, dir) + `
bazel_dep(name="protobuf", version="36.2")
bazel_dep(name="rules_python", version="2.5.2")
bazel_dep(name="bazel_lib", version="3.7.0")
bazel_dep(name="rules_img", version="0.3.28")
bazel_dep(name="bazel_features", version="1.55.0")`,
		"BUILD": "",
		"maestro/otel_collector/BUILD": `load("@rules_go//go:def.bzl", "go_binary")
load("@rules_img//img:image.bzl", "image_from_binary")
platform(name="linux_arm64", constraint_values=["@platforms//os:linux", "@platforms//cpu:aarch64"])
platform(name="linux_amd64", constraint_values=["@platforms//os:linux", "@platforms//cpu:x86_64"])
go_binary(name="collector", pure="on", srcs=["main.go"] + select({
    "@platforms//cpu:aarch64": ["config_arm64.go"],
    "@platforms//cpu:x86_64": ["config_amd64.go"],
}))
image_from_binary(name="image", binary=":collector", path="/app/collector", platforms=[":linux_amd64", ":linux_arm64"])
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")
filegroup(name="layout", srcs=[":image"], output_group="oci_layout")`,
		"maestro/otel_collector/main.go": `package main
import ("fmt"; "runtime")
func main() { fmt.Println("collector", runtime.GOOS, runtime.GOARCH, config) }
`,
		"maestro/otel_collector/config_amd64.go": "package main\nconst config = 1\n",
		"maestro/otel_collector/config_arm64.go": "package main\nconst config = 2\n",
	})
	t.Setenv(goImageProject.src, dir)
}

func editGoImage(t testing.TB, dir string) {
	t.Helper()
	writeWorkspace(t, dir, map[string]string{"maestro/otel_collector/config_arm64.go": "package main\nconst config = 3\n"})
}

func imageIndexWorkspace(t testing.TB) {
	t.Helper()
	imageWorkspace(t)
	writeWorkspace(t, os.Getenv(imageProject.src), map[string]string{
		"multi/BUILD": `load("@rules_img//img:image.bzl", "image_from_binary")
load(":app.bzl", "app")
platform(name="linux_arm64", constraint_values=["@platforms//os:linux", "@platforms//cpu:aarch64"])
platform(name="linux_amd64", constraint_values=["@platforms//os:linux", "@platforms//cpu:x86_64"])
app(name="server", script=select({"@platforms//cpu:aarch64":"arm64.sh", "//conditions:default":"amd64.sh"}))
image_from_binary(name="image", binary=":server", path="/app/server", platforms=[":linux_amd64", ":linux_arm64"])
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")
filegroup(name="layout", srcs=[":image"], output_group="oci_layout")`,
		"multi/app.bzl": `def _app(ctx):
    out = ctx.actions.declare_file(ctx.label.name)
    ctx.actions.run_shell(
        inputs = [ctx.file.script],
        outputs = [out],
        arguments = [ctx.file.script.path, out.path],
        command = 'cat "$1" > "$2" && chmod +x "$2"',
        use_default_shell_env = True,
    )
    return [DefaultInfo(executable=out, runfiles=ctx.runfiles())]
app = rule(implementation=_app, executable=True, attrs={"script":attr.label(allow_single_file=True)})`,
		"multi/amd64.sh": "#!/bin/sh\necho amd64\n",
		"multi/arm64.sh": "#!/bin/sh\necho arm64\n",
	})
}

func editImageIndex(t testing.TB, dir string) {
	t.Helper()
	writeWorkspace(t, dir, map[string]string{"multi/arm64.sh": "#!/bin/sh\necho arm64-v2\n"})
}

func TestOCIIndex(t *testing.T) {
	imageIndexWorkspace(t)
	checkImageEdit(t, imageIndexProject, editImageIndex, "multi/image_digest", 6)
}

func TestGoOCIIndex(t *testing.T) {
	goImageWorkspace(t)
	checkImageEdit(t, goImageProject, editGoImage, "maestro/otel_collector/image_digest", 7)
}

func pyImageWorkspace(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": imageModule(t) + `
register_toolchains("@rules_python//python/runtime_env_toolchains:all")`,
		"tools/oci/hermetic_python/BUILD": `load("@rules_python//python:py_library.bzl", "py_library")
load("@rules_python//python:py_binary.bzl", "py_binary")
load("@rules_img//img:image.bzl", "image_from_binary")
py_library(name="core", srcs=["core.py"])
py_binary(name="worker", srcs=["worker.py"], deps=[":core"], legacy_create_init=False)
image_from_binary(name="image", binary=":worker", path="/app/worker")
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")
filegroup(name="layout", srcs=[":image"], output_group="oci_layout")`,
		"tools/oci/hermetic_python/worker.py": "from tools.oci.hermetic_python import core\nprint(core.status())\n",
		"tools/oci/hermetic_python/core.py":   "def status(): return 'ready'\n",
	})
	t.Setenv(imageProject.src, dir)
}

func editPyImage(t testing.TB, dir string) {
	t.Helper()
	writeWorkspace(t, dir, map[string]string{"tools/oci/hermetic_python/core.py": "def status(): return 'changed'\n"})
}

// The layer includes the executable's repository mapping. Even dependencies
// with no files in the layer (such as bazel_tools) can contribute rows.
func TestPyOCI(t *testing.T) {
	pyImageWorkspace(t)
	checkImageEdit(t, pyImageProject, editPyImage, "tools/oci/hermetic_python/image_digest", 4)
}

// Let the upstream hub select its default hermetic distribution. The "auto"
// flag advertises "install_only" via FeatureFlagInfo, even though its raw
// BuildSettingInfo value remains "auto".
func TestHermeticPythonRuntime(t *testing.T) {
	t.Run("default", func(t *testing.T) { checkPythonRuntime(t, false) })
	t.Run("3.15", func(t *testing.T) { checkPythonRuntime(t, true) })
}

func pythonRuntimeOracle(t testing.TB, image bool) (project, string, map[string]fingerprint) {
	t.Helper()
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	dir := t.TempDir()
	module := imageModule(t)
	p := project{"rules_python hermetic runtime", "PY_RUNTIME_SRC", []string{"//tools/oci/hermetic_python:jammy"}, 2}
	build := `load(":runtime.bzl", "runtime")
runtime(name="jammy")`
	if image {
		p = hermeticImageProject
		module += `
python = use_extension("@rules_python//python/extensions:python.bzl", "python")
python.defaults(python_version="3.15")
python.toolchain(python_version="3.15")
use_repo(python, "python_3_15", "pythons_hub")
register_toolchains("@pythons_hub//:all")`
		build = `load("@rules_python//python:py_binary.bzl", "py_binary")
load("@rules_img//img:image.bzl", "image_from_binary")
` + build + `
py_binary(name="worker", srcs=["worker.py"], legacy_create_init=False)
image_from_binary(name="image", binary=":worker", path="/app/worker")
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")`
		writeWorkspace(t, dir, map[string]string{"tools/oci/hermetic_python/worker.py": "import sys\nprint(sys.version)\n"})
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel":                    module,
		"tools/oci/hermetic_python/BUILD": build,
		"tools/oci/hermetic_python/runtime.bzl": `TYPE = "@bazel_tools//tools/python:toolchain_type"
def _impl(ctx):
    rt = ctx.toolchains[TYPE].py3_runtime
    paths = sorted([f.short_path for f in rt.files.to_list()])
    ctx.actions.write(ctx.outputs.files, "\n".join([rt.python_version, rt.interpreter.short_path] + paths))
    ctx.actions.run_shell(
        inputs = [rt.interpreter],
        outputs = [ctx.outputs.digest],
        command = "sha256sum < %s > %s" % (rt.interpreter.path, ctx.outputs.digest.path),
        use_default_shell_env = True,
    )
runtime = rule(implementation=_impl, toolchains=[TYPE],
               outputs={"files":"%{name}.files", "digest":"%{name}.sha256"})`,
	})
	t.Setenv(p.src, dir)
	oracle := p.checkout(t)
	args := bazel9Args(t.TempDir(), "build", "--repo_env=RULES_PYTHON_PYCACHE_DIR=/dev/null")
	run(t, oracle, os.Getenv("BAZEL_9"), append(args, p.targets...)...)
	return p, oracle, p.products(t, filepath.Join(oracle, "bazel-bin"))
}

func checkPythonRuntime(t *testing.T, image bool) {
	s := setup(t)
	p, oracle, want := pythonRuntimeOracle(t, image)
	p.targets = append([]string{"--repository_disable_download"}, p.targets...)
	_, _, primed := s.checkProjectCaches(t, p, want)
	if !image {
		return
	}
	const pkg = "tools/oci/hermetic_python"
	// A BUILD edit forces analysis in a fresh checkout. The reproducible
	// SDK walk must be reusable even after the original tarball is gone.
	reload := p.checkout(t)
	editArchiveSource(t, filepath.Join(reload, pkg, "BUILD"), `runtime(name=`, "# reload\nruntime(name=")
	dist := os.Getenv("BAZEL_DISTDIR")
	omitDistFiles(t, "cpython-3.15.", ".tar.gz")
	if st := s.build(t, reload, primed, p.targets...); st.Hit || st.Executed != 0 || st.Restored != p.actions() {
		t.Fatalf("expected cached SDK and actions after BUILD edit: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(reload, "fazel-bin")))
	t.Setenv("BAZEL_DISTDIR", dist)
	// Bazel 7 can't parse rules_python 2.5.2's flag_alias. Check Fazel's
	// legacy native-rule mode against Bazel 9 with the old repo separator.
	// The Windows cc_import targets in the SDK must stay unconfigured.
	t.Setenv("USE_BAZEL_VERSION", "7.6.0")
	legacy := p.checkout(t)
	s.build(t, legacy, t.TempDir(), p.targets...)
	report := filepath.Join(oracle, "bazel-bin", pkg, "jammy.files")
	data, err := os.ReadFile(report)
	if err != nil || !strings.Contains(string(data), "rules_python++python+python_3_15_") {
		t.Fatalf("expected the Python 3.15 runtime: %v", err)
	}
	expected := strings.ReplaceAll(string(data), "rules_python++python+", "rules_python~~python~")
	got, err := os.ReadFile(filepath.Join(legacy, "fazel-bin", pkg, "jammy.files"))
	if err != nil || string(got) != expected {
		t.Fatalf("legacy Python 3.15 runtime file list differs: %v", err)
	}
	digest := pkg + "/jammy.sha256"
	if p.scan(t, filepath.Join(legacy, "fazel-bin"), legacy)[digest] != want[digest] {
		t.Fatal("legacy Python 3.15 interpreter differs")
	}
}

func BenchmarkHermeticPythonEdits(b *testing.B) {
	s := setup(b)
	p, _, want := pythonRuntimeOracle(b, true)
	const file = "tools/oci/hermetic_python/BUILD"
	src, err := os.ReadFile(filepath.Join(os.Getenv(p.src), file))
	if err != nil {
		b.Fatal(err)
	}
	s.benchmarkEdits(b, p, want, 0, func(dir string, i int) {
		writeWorkspace(b, dir, map[string]string{file: fmt.Sprintf("%s\n# edit %d\n", src, i)})
	})
}

func jammyWorkspace(t testing.TB) {
	t.Helper()
	const snapshot = "https://snapshot.ubuntu.com/ubuntu/20240301T030400Z"
	const key = "jammy/main/amd64/"
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": imageModule(t) + `
bazel_dep(name="rules_distroless", version="0.9.4")
bazel_dep(name="aspect_bazel_lib", version="2.22.5")
bazel_dep(name="tar.bzl", version="0.10.4")
bazel_dep(name="yq.bzl", version="0.3.4")
apt = use_extension("@rules_distroless//apt:extensions.bzl", "apt")
apt.sources_list(types=["deb"], uris=["` + snapshot + `"], suites=["jammy"],
                 components=["main"], architectures=["amd64"])
apt.install(dependency_set="jammy", suites=["jammy"], packages=["ca-certificates:amd64"])
use_repo(apt, "jammy")`,
		"MODULE.bazel.lock": `{"lockFileVersion":28, "registryFileHashes":{}, "selectedYankedVersions":{},
"moduleExtensions":{}, "factsVersions":{}, "facts":{"@@rules_distroless+//apt:extensions.bzl%apt":{
  "formats":{"` + key + `Contents/` + snapshot + `":"unavailable","` + key + `Packages/` + snapshot + `":".xz"},
  "indices":{"` + key + `Packages/` + snapshot + `":"sha256-N8tX8VVMv6ccWinun/7hipqMF4K7BWjgh0t/9M6PnBE="}
}}}`,
		"BUILD": `load("@rules_img//img:layer.bzl", "layer_from_tar")
load("@rules_img//img:image.bzl", "image_manifest")
genrule(name="control", srcs=["@jammy//ca-certificates/amd64:control"], outs=["control.tar.zst"], cmd="cp $< $@")
layer_from_tar(name="certificates", src="@jammy//ca-certificates/amd64:data")
image_manifest(name="image", layers=[":certificates"], env_file="runtime.env")
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")`,
		"runtime.env": "SSL_CERT_DIR=/etc/ssl/certs\n",
	})
	t.Setenv(jammyProject.src, dir)
}

func editJammy(t testing.TB, dir string) {
	t.Helper()
	writeWorkspace(t, dir, map[string]string{"runtime.env": "SSL_CERT_DIR=/etc/ssl/certs:/opt/certs\n"})
}

func BenchmarkJammy(b *testing.B) {
	jammyWorkspace(b)
	benchmarkProjects(b, []project{jammyProject}, `- Reproduce with `+"`./scripts/benchmark.sh --jammy 3`"+`. The upstream apt
  extension reads the Jammy amd64 package index from the 2024-03-01 03:04 UTC
  Ubuntu snapshot. Nix provides the index, ca-certificates 20211016 and tools
  offline. Fetching from Ubuntu is outside the timer.
- Both tools use eight jobs. Tool order alternates. Bazel runs in batch mode
  with a pre-extracted installation. Checkout and comparison are untimed.
  Fresh HTTP workers use empty local caches.
- Changing SSL_CERT_DIR in the image environment must change the OCI tarball
  and rerun only the manifest and tarball actions.
`)
}

func TestJammyCertificates(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	jammyWorkspace(t)
	p := jammyProject
	oracle := p.checkout(t)
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
	want := p.products(t, filepath.Join(oracle, "bazel-bin"))
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	// Without facts the extension probes multiple encodings asynchronously.
	// Only the URL-scoped metadata entry should supply the unpinned index.
	if err := os.Remove(filepath.Join(dir, "MODULE.bazel.lock")); err != nil {
		t.Fatal(err)
	}
	omitDistFiles(t, "Packages", "")
	if st := s.build(t, dir, local, p.targets...); st.Hit || st.Restored != p.actions() {
		t.Fatalf("expected offline resolution without facts: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Restored != p.actions() {
		t.Fatalf("offline index reuse: %+v", st)
	}
	// A valid-looking .deb filename is not enough to trust its contents.
	const deb = "ca-certificates_20211016_all.deb"
	omitDistFiles(t, deb, "")
	writeWorkspace(t, os.Getenv("BAZEL_DISTDIR"), map[string]string{deb: "!<arch>\n"})
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+t.TempDir(), "--repository_disable_download", "//:control")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "checksum mismatch for "+deb) {
		t.Fatalf("expected rejected package: %v: %s", err, out)
	}
}

// Exercise the upstream images extension and its sync-oci-ref-graph tool,
// including generated hub labels and the platform alias on image_import.
func TestOCIPull(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	const config = `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	const media = "application/vnd.oci.image."
	configDigest := "sha256:" + cache.Digest([]byte(config))
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"%smanifest.v1+json","config":{"mediaType":"%sconfig.v1+json","size":%d,"digest":"%s"},"layers":[]}`, media, media, len(config), configDigest)
	digest := "sha256:" + cache.Digest([]byte(manifest))
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data, kind string
		switch r.URL.Path {
		case "/v2/":
			w.Write([]byte("{}"))
			return
		case "/v2/demo/base/manifests/" + digest:
			data, kind = manifest, "manifest"
		case "/v2/demo/base/blobs/" + configDigest:
			data, kind = config, "config"
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", media+kind+".v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:"+cache.Digest([]byte(data)))
		w.Write([]byte(data))
	}))
	defer registry.Close()
	imageWorkspace(t)
	p := project{name: "rules_img base image", src: imageProject.src, targets: []string{"//:image", "//:tarball", "//:list"}, count: 12}
	dir := os.Getenv(p.src)
	module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": string(module) + fmt.Sprintf(`
images = use_extension("@rules_img//img:extensions.bzl", "images")
images.pull(name="base", registry=%q, repository="demo/base", digest=%q)
use_repo(images, "rules_img_images.bzl")`, strings.TrimPrefix(registry.URL, "http://"), digest),
		"BUILD": `load("@rules_img_images.bzl", "image")
load("@rules_img//img:image.bzl", "image_manifest")
image_manifest(name="image", base=image("base"), env={"HELLO":"world"})
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")
genrule(name="list", srcs=["@rules_img_images.bzl//:inventory.json"], outs=["inventory.json"], cmd="cat $< > $@")`,
	})
	ref := p.checkout(t)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", append([]string{"--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}, p.targets...)...)...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	local := t.TempDir()
	cold := p.checkout(t)
	st := s.build(t, cold, local, p.buildArgs()...)
	if st.Executed != 8 || st.Restored != 0 {
		t.Fatalf("cold pull: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(cold, "fazel-bin")))
	registry.Close()
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	for _, httpWorker := range []bool{false, true} {
		args, disk := p.buildArgs(), local
		if httpWorker {
			args, disk = append([]string{"--remote-cache=" + remote.URL}, args...), t.TempDir()
		}
		fresh := p.checkout(t)
		st := s.build(t, fresh, disk, args...)
		if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 8 {
			t.Fatalf("registry offline: %+v", st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(fresh, "fazel-bin")))
		t.Logf("registry offline, HTTP=%t: %d products matched Bazel, %+v", httpWorker, len(want), st)
	}
}

func checkImageEdit(t *testing.T, p project, edit func(testing.TB, string), digest string, rerun int) {
	t.Helper()
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		t.Helper()
		flags := []string{"--jobs=8", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}
		if p.name == goImageProject.name {
			flags = append(flags, "--spawn_strategy=processwrapper-sandbox")
		}
		flags = append(flags, p.targets...)
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", flags...)...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	fz := p
	fz.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, fz, want)
	edit(t, dir)
	edit(t, ref)
	edited := build()
	if want[digest] == edited[digest] {
		t.Fatalf("source edit did not change %s", digest)
	}
	st := s.build(t, dir, local, fz.targets...)
	if !st.Hit || st.Executed != rerun || st.Restored != p.actions()-rerun {
		t.Fatalf("expected %d actions after editing %s: %+v", rerun, p.name, st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
	t.Logf("source edit matched %d Bazel products: %+v", len(edited), st)
}

func BenchmarkPyOCI(b *testing.B) {
	pyImageWorkspace(b)
	benchmarkProjects(b, []project{pyImageProject}, `- Reproduce with `+"`./scripts/benchmark.sh --py-oci 3`"+`. Upstream rules_python
  2.5.2 builds a py_binary with a py_library dependency and the runtime
  environment toolchain. The image expects Python on PATH at runtime.
  Compare the launcher, virtual environment, repository mapping, layer,
  manifest, OCI tarball and unpacked layout, including symlink destinations.
- Eight jobs and pinned offline inputs. Tool order alternates. Bazel runs
  in batch mode with a pre-extracted installation. Checkout and comparison
  are untimed. HTTP workers start with empty local caches.
- Editing the imported Python module must change the tarball and rerun
  only the layer, manifest, layout and tarball actions.
`)
}

func BenchmarkGoOCI(b *testing.B) {
	goImageWorkspace(b)
	benchmarkProjects(b, []project{goImageProject}, `- Reproduce with `+"`./scripts/benchmark.sh --go-oci 3`"+`. Build a pure Go
  collector with Go 1.27.4 for Linux AMD64 and ARM64 via image_from_binary.
  Compare the two standard libraries and binaries, execution tools, layers,
  manifests, index, OCI tarball and unpacked layout, including symlinks.
- Eight jobs, offline inputs and alternating tool order. Bazel runs in batch
  mode with processwrapper sandboxing and a pre-extracted installation.
  Checkout and verification are untimed. HTTP workers start with empty caches.
- Editing the ARM64 configuration rebuilds its binary, layer and manifest,
  then the shared index, layout and tarball.
`)
}

func BenchmarkOCIIndex(b *testing.B) {
	imageIndexWorkspace(b)
	benchmarkProjects(b, []project{imageIndexProject}, `- Reproduce with `+"`./scripts/benchmark.sh --oci-index 3`"+`. The upstream
  image_from_binary macro builds a Linux AMD64 and ARM64 index. Each
  platform selects its own script. Compare both configured output trees,
  the index, OCI tarball, unpacked blobs and relative symlinks.
- Eight jobs, offline inputs and alternating tool order. Bazel runs in batch
  mode with a pre-extracted installation. Checkout and verification are
  untimed. HTTP workers start with empty local caches.
- Editing the ARM64 script reruns its executable, layer and manifest, then
  the shared index, tarball and layout. The AMD64 branch stays cached.
`)
}

func imageModule(t testing.TB) string {
	t.Helper()
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	return string(module) + `
bazel_dep(name="rules_img", version="0.3.28")
bazel_dep(name="bazel_features", version="1.55.0")`
}

func imageWorkspace(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel":    imageModule(t),
		"tools/oci/BUILD": "",
		"tools/oci/defs.bzl": `load("@rules_img//img:layer.bzl", "image_layer")
load("@rules_img//img:image.bzl", "image_manifest")

def package_image(name, service, config):
    native.genrule(name="run", outs=["entrypoint"], srcs=["run.sh"], cmd="cat $< > $@", executable=True)
    image_layer(
        name="rootfs",
        srcs={"/etc/config":config, "/app/run":":run"},
        symlinks={"/usr/bin/run":"/app/run"},
    )
    image_manifest(name=name, layers=[":rootfs"], env={"SERVICE": service}, entrypoint=["/app/run"])
    native.filegroup(name="tarball", srcs=[":"+name], output_group="oci_tarball")
    native.filegroup(name="layout", srcs=[":"+name], output_group="oci_layout")`,
		"maestro/otel_collector/BUILD": `load("//tools/oci:defs.bzl", "package_image")
package_image(name="image", service="collector", config="config.yaml")`,
		"maestro/otel_collector/config.yaml": "receivers: {}\n",
		"maestro/otel_collector/run.sh":      "#!/bin/sh\nexec otelcol --config=/etc/config\n",
		"tools/oci/hermetic_python/BUILD": `load("//tools/oci:defs.bzl", "package_image")
package_image(name="image", service="python", config="main.py")`,
		"tools/oci/hermetic_python/main.py": "print('ready')\n",
		"tools/oci/hermetic_python/run.sh":  "#!/bin/sh\nexec python3 /etc/config\n",
	})
	t.Setenv(imageProject.src, dir)
}

func editImage(t testing.TB, dir string) {
	t.Helper()
	writeWorkspace(t, dir, map[string]string{"maestro/otel_collector/config.yaml": "receivers: {otlp: {}}\n"})
}

func BenchmarkOCI(b *testing.B) {
	imageWorkspace(b)
	benchmarkProjects(b, []project{imageProject}, `- Reproduce with `+"`./scripts/benchmark.sh --oci 3`"+`. Each image has a generated
  entrypoint, a configuration file, a symlink and its own environment.
  Compare the two compressed layers, metadata, image JSON, digests, OCI
  tarballs, entrypoints and shared labels file. TestOCIImages separately
  checks the unpacked layouts and their relative blob links.
- Eight jobs, pinned offline inputs and alternating tool order. Bazel 9.3.3
  runs in batch mode with a pre-extracted installation. Checkout and
  verification are untimed. Fresh checkouts share disk caches; HTTP workers
  have empty disk caches and independently primed loopback servers.
- Editing only the collector configuration must change its tarball and rerun
  just its layer, manifest and tarball. Both entrypoints and the other image
  remain cached.
`)
}

func TestOCIImages(t *testing.T) {
	s := setup(t)
	imageWorkspace(t)
	p := imageProject
	// Resolve Buf and APE before the image tools. Buf returns metadata
	// with attrs_for_reproducibility. APE passes an ordered tuple of
	// Cosmos releases to a repository rule's string_list attribute.
	editArchiveSource(t, filepath.Join(os.Getenv(p.src), "MODULE.bazel"), `module(name = "demo")`, `module(name = "demo")
bazel_dep(name = "rules_buf", version = "0.6.1")
buf = use_extension("@rules_buf//buf:extensions.bzl", "buf")
buf.toolchains(version = "v1.47.2", sha256 = "1b37b75dc0a777a0cba17fa2604bc9906e55bb4c578823d8b7a8fe3fc9fe4439")
use_repo(buf, "rules_buf_toolchains")
register_toolchains("@rules_buf_toolchains//:all")
bazel_dep(name = "ape", version = "1.0.1")
register_toolchains("@ape//ape/toolchain/...")`)
	const pkg = "maestro/otel_collector"
	writeWorkspace(t, os.Getenv(p.src), map[string]string{
		pkg + "/app.bzl": `def _app(ctx):
    exe = ctx.actions.declare_file(ctx.label.name)
    ctx.actions.write(exe, "#!/bin/sh\necho ready\n", is_executable=True)
    files = ctx.runfiles(files=[ctx.file.data])
    links = ctx.runfiles(
        symlinks={"resources/config": ctx.file.data, "resources/banner": ctx.file.banner},
        root_symlinks={"greeting": ctx.file.banner},
    )
    return [DefaultInfo(executable=exe, runfiles=files.merge(links))]
app = rule(implementation=_app, executable=True, attrs={
    "data": attr.label(allow_single_file=True),
    "banner": attr.label(allow_single_file=True),
})`,
		pkg + "/banner.txt": "welcome\n",
	})
	editArchiveSource(t, filepath.Join(os.Getenv(p.src), pkg, "BUILD"), `load("//tools/oci:defs.bzl", "package_image")`, `load("//tools/oci:defs.bzl", "package_image")
load("@rules_img//img:image.bzl", "image_from_binary")
load("@rules_img//img:layer.bzl", "image_layer")
load(":app.bzl", "app")
app(name="app", data="config.yaml", banner="banner.txt")
image_from_binary(name="app_image", binary=":app", path="/app/server")
image_layer(name="server", srcs={"/bin/server":":app"})`)
	p.targets = append(p.targets, "//maestro/otel_collector:layout", "//tools/oci/hermetic_python:layout")
	p.count += 10 // two layouts, each with an index, marker and three blobs
	p.targets = append(p.targets, "//maestro/otel_collector:app_image", "//maestro/otel_collector:server")
	p.count += 10 // executable, repo mapping, two layers with metadata, four manifest products
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		t.Helper()
		flags := append([]string{"--jobs=8", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}, p.targets...)
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", flags...)...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	t.Setenv("USE_BAZEL_VERSION", "")
	dir := p.checkout(t)
	s.build(t, dir, t.TempDir(), p.buildArgs()...)
	got := p.products(t, filepath.Join(dir, "fazel-bin"))
	// Only the external repository separator differs between loader modes.
	const labels = "/img/settings/empty_additional_image_labels.txt"
	got["external/rules_img+"+labels] = got["external/rules_img~"+labels]
	delete(got, "external/rules_img~"+labels)
	compareProducts(t, want, got)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	offline := p
	offline.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, offline, want)
	for _, workspace := range []string{dir, ref} {
		editImage(t, workspace)
	}
	edited := build()
	const tar = "maestro/otel_collector/image_oci_layout.tar"
	if want[tar] == edited[tar] {
		t.Fatal("configuration change did not reach OCI tarball")
	}
	if st := s.build(t, dir, local, p.buildArgs()...); !st.Hit || st.Executed != 7 || st.Restored != 9 {
		t.Fatalf("expected only collector layers, manifests, layout and tarball: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
	for _, workspace := range []string{dir, ref} {
		writeWorkspace(t, workspace, map[string]string{pkg + "/banner.txt": "new greeting\n"})
	}
	want = edited
	edited = build()
	if want[pkg+"/app_image_digest"] == edited[pkg+"/app_image_digest"] {
		t.Fatal("symlink-only input did not reach the image")
	}
	if st := s.build(t, dir, local, p.buildArgs()...); !st.Hit || st.Executed != 3 || st.Restored != 13 {
		t.Fatalf("expected only executable layers and their manifest: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

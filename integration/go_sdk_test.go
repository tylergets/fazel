package integration_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"fazel/internal/build"
	"fazel/internal/cache"
)

const goSDKModule = `bazel_dep(name="rules_go", version="0.65.0")
bazel_dep(name="platforms", version="1.1.0")
bazel_dep(name="rules_cc", version="0.2.30")
bazel_dep(name="rules_shell", version="0.10.0")
go_sdk = use_extension("@rules_go//go:extensions.bzl", "go_sdk")
go_sdk.download(name="go_sdk", version="1.27.4")
use_repo(go_sdk, "go_sdk", "go_toolchains")
register_toolchains("@go_toolchains//:all")
`

var goGenerator = project{"rules_go 0.65.0 OpenAPI generator", "GO_GENERATOR_SRC", []string{"//:schema"}, 397}

// Go declares these fragments for every target, even on Linux where
// cgo never invokes the Apple toolchain.
func TestGoHostConfiguration(t *testing.T) {
	s := setup(t)
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		module := "module(name=\"demo\")\nbazel_dep(name=\"platforms\",version=\"1.1.0\")"
		if version != "" {
			data, err := os.ReadFile("cc9/MODULE.bazel")
			if err != nil {
				t.Fatal(err)
			}
			module = string(data)
		}
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": module,
			"BUILD": `load("//defs:rules.bzl", "report")
filegroup(name="data")
config_setting(name="sometimes", values={"strip":"sometimes", "force_pic":"false"})
config_setting(name="always", values={"strip":"always", "force_pic":"false"})
strip = select({":sometimes":"sometimes", ":always":"always", "//conditions:default":"other"})
report(name="tool", strip=strip)
report(name="host", strip=strip, tool=":tool", plain=":data")`,
			"lib/BUILD":  `filegroup(name="data", visibility=["//visibility:public"])`,
			"defs/BUILD": `filegroup(name="data", visibility=["//visibility:public"])`,
			"lib/fields.bzl": `def dep():
    return attr.label(default=":data")`,
			"defs/rules.bzl": `load("//lib:fields.bzl", "dep")
Tool = provider(fields=["settings"])
def _impl(ctx):
    settings = [ctx.attr.strip, ctx.attr.dep.label, ctx.attr.plain.label]
    if not ctx.attr.tool:
        return [Tool(settings=settings)]
    apple = ctx.fragments.apple
    target = ctx.attr._xcode
    xc = target[apple_common.XcodeVersionConfig]
    fields = [type(apple), apple.single_arch_cpu, apple.single_arch_platform,
              target.label, type(xc), xc.xcode_version(), xc.availability(),
              sorted(xc.execution_info().items()), ctx.configuration.host_path_separator,
              ctx.fragments.cpp.copts, ctx.coverage_instrumented(),
              ctx.coverage_instrumented(target)] + settings + ctx.attr.tool[Tool].settings
    out = ctx.actions.declare_file("report.txt")
    ctx.actions.write(out, "\n".join([str(f) for f in fields]))
    return [DefaultInfo(files=depset([out]))]
report = rule(implementation=_impl, fragments=["apple","cpp"], attrs={
    "_xcode": attr.label(default=configuration_field(fragment="apple", name="xcode_config_label")),
    "strip": attr.string(),
    "tool": attr.label(cfg="exec"),
    "dep": dep(),
    "plain": attr.label(default=":data"),
})`,
		})
		if version == "" {
			s.bazel(t, dir, "--enable_bzlmod", "--registry=file://"+os.Getenv("BAZEL_REGISTRY"), "//:host")
		} else {
			run(t, dir, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:host")...)
		}
		s.build(t, dir, t.TempDir(), "--repository_disable_download", "//:host")
		want, err := os.ReadFile(filepath.Join(dir, "bazel-bin/report.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/report.txt")); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("version=%q: %v\nBazel: %s\nFazel: %s", version, err, want, got)
		}
	}
}

func goWorkspace(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	module := "module(name = \"demo\")\n" + goGeneratorModule(t, dir) + `
bazel_dep(name="protobuf", version="36.2")
bazel_dep(name="rules_python", version="2.5.2")
bazel_dep(name="bazel_lib", version="3.7.0")
`
	writeWorkspace(t, dir, map[string]string{"MODULE.bazel": module, "BUILD": schemaRule})
	t.Setenv(goGenerator.src, dir)
}

const schemaRule = `genrule(name="schema", tools=["//ionic/api/cmd/openapi:openapi"],
    outs=["schema.json"], cmd="$(location //ionic/api/cmd/openapi:openapi) > $@")`

func goGeneratorModule(t testing.TB, dir string) string {
	t.Helper()
	module := strings.Replace(goSDKModule, `version="1.27.4")`, `version="1.27.4",
    sdks={"linux_amd64": ["go1.27.4.linux-amd64.tar.gz", "7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840"]})`, 1) + `
bazel_dep(name="bazel_skylib", version="1.9.2")
bazel_dep(name="supply-chain-go", version="0.0.7")
`
	if _, err := os.Stat("/usr/bin/env"); os.IsNotExist(err) {
		// The Nix sandbox has no /usr/bin/env for the bootstrap script.
		module += `single_version_override(module_name="rules_go", patches=["//:go-bash.patch"], patch_strip=1)
`
		writeWorkspace(t, dir, map[string]string{"go-bash.patch": `--- a/go/private/rules/binary_wrapper.sh
+++ b/go/private/rules/binary_wrapper.sh
@@ -1 +1 @@
-#!/usr/bin/env bash
+#!` + os.Getenv("BAZEL_SH") + `
`})
	}
	writeWorkspace(t, dir, map[string]string{
		"ionic/api/BUILD.bazel": `load("@rules_go//go:def.bzl", "go_library")
go_library(name="api", srcs=["api.go"], importpath="example.org/demo/api", visibility=["//visibility:public"])`,
		"ionic/api/api.go": "package api\nconst Version = \"3.1.0\"\n",
		"ionic/api/cmd/openapi/BUILD.bazel": `load("@rules_go//go:def.bzl", "go_binary")
go_binary(name="openapi", srcs=["main.go"], deps=["//ionic/api:api"], visibility=["//visibility:public"])`,
		"ionic/api/cmd/openapi/main.go": `package main
import ("fmt"; "example.org/demo/api")
func main() { fmt.Printf("{\"openapi\":%q}", api.Version) }
`,
	})
	return module
}

const gazelleModule = `
bazel_dep(name="gazelle", version="0.51.3")
bazel_dep(name="package_metadata", version="0.0.7")
go_deps = use_extension("@gazelle//:extensions.bzl", "go_deps")
go_deps.from_file(go_mod="//:go.mod")
use_repo(go_deps, "com_github_google_uuid")
`

const uuidMod = "module example.org/demo\ngo 1.26.0\nrequire github.com/google/uuid v1.6.0\n"

var gazelleRepoFlags = []string{"--repo_env=GO_REPOSITORY_USE_HOST_CACHE", "--repo_env=GOPATH",
	"--repo_env=GOMODCACHE", "--repo_env=GOCACHE", "--repo_env=GOPROXY"}

func gazelleCaches(t testing.TB, proxy string) {
	t.Helper()
	t.Setenv("GO_REPOSITORY_USE_HOST_CACHE", "1")
	t.Setenv("GOPROXY", os.Getenv(proxy))
	t.Setenv("GOPATH", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv("GOMODCACHE", t.TempDir())
	// Go makes extracted modules read-only.
	t.Cleanup(func() {
		if err := exec.Command("go", "clean", "-modcache").Run(); err != nil {
			t.Error(err)
		}
	})
}

func TestVitestGoGenerator(t *testing.T) {
	s := setup(t)
	p := vitestProject
	// Exercise the actual repository bootstrap, including go env, the
	// vendored Gazelle tools, module verification and BUILD generation.
	gazelleCaches(t, "GO_MODULE_PROXY")
	checkout := func(llvm bool) string {
		dir := vitestProject.checkout(t)
		read := func(file string) string {
			data, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		// Swift's extension declares swift-protobuf with a trailing slash
		// in strip_prefix. Register its tools without fetching the unused SDKs.
		module := read("MODULE.bazel") + `
bazel_dep(name="rules_swift", version="3.1.2")
swift = use_extension("@rules_swift//swift:extensions.bzl", "non_module_deps")
use_repo(swift, "build_bazel_rules_swift_local_config")
register_toolchains("@build_bazel_rules_swift_local_config//:all")
register_toolchains("//architect/processors/step_scene:nix_python")
register_toolchains("@rules_python//python/runtime_env_toolchains:all")
` + goGeneratorModule(t, dir) + gazelleModule + `
bazel_dep(name="llvm", version="0.8.27")
glibc = use_extension("@llvm//runtimes/glibc/extension:glibc.bzl", "glibc")
use_repo(glibc, "glibc")
register_toolchains("@glibc//:all")
`
		if llvm {
			module += `register_toolchains("@llvm//toolchain:all")`
		}
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": module,
			"BUILD":        strings.ReplaceAll(read("BUILD"), `data = [":lib",`, `data = [":schema", "//architect/processors/step_scene:data", ":lib",`) + "\n" + schemaRule,
			"go.mod":       uuidMod,
			"go.sum":       uuidSum,
			// The first py_library forwards an empty linking context. The
			// second merges that context with two CcInfo dependencies.
			"architect/processors/step_scene/BUILD": `load("@rules_python//python:py_library.bzl", "py_library")
load("@rules_python//python:py_binary.bzl", "py_binary")
load("@rules_python//python:py_runtime.bzl", "py_runtime")
load("@rules_python//python:py_runtime_pair.bzl", "py_runtime_pair")
load(":scene.bzl", "link", "scene")
py_runtime(name="nix", interpreter_path="` + os.Getenv("FAZEL_PYTHON") + `",
    stub_shebang="#!` + os.Getenv("FAZEL_PYTHON") + `", python_version="PY3")
py_runtime_pair(name="pair", py3_runtime=":nix")
toolchain(name="nix_python", toolchain=":pair", toolchain_type="@rules_python//python:toolchain_type")
link(name="geometry")
link(name="mesh")
py_library(name="core", srcs=["core.py"])
py_library(name="compiler", srcs=["compiler.py"], deps=[":core", ":geometry", ":mesh"])
py_binary(name="compile_step_scene", srcs=["compile_step_scene.py"], deps=[":compiler"], legacy_create_init=False)
scene(name="data", dep=":compiler", tool=":compile_step_scene", visibility=["//:__pkg__"])`,
			"architect/processors/step_scene/core.py": `def scene(parts):
    return {"parts": parts}
`,
			"architect/processors/step_scene/compiler.py": `import json
from architect.processors.step_scene.core import scene
def compile_scene(parts):
    return json.dumps(scene(parts))
`,
			"architect/processors/step_scene/compile_step_scene.py": `from pathlib import Path
import sys
from architect.processors.step_scene.compiler import compile_scene
Path(sys.argv[1]).write_text(compile_scene(sys.argv[2:]))
`,
			"architect/processors/step_scene/scene.bzl": `load("@rules_cc//cc/common:cc_info.bzl", "CcInfo")
load("@rules_cc//cc/common:cc_common.bzl", "cc_common")
load("@rules_python//python:py_cc_link_params_info.bzl", "PyCcLinkParamsInfo")
def _link(ctx):
    item = cc_common.create_linker_input(owner=ctx.label)
    linking = cc_common.create_linking_context(linker_inputs=depset([item], order="topological"))
    return [CcInfo(linking_context=linking)]
link = rule(implementation=_link)
def _scene(ctx):
    info = ctx.attr.dep[PyCcLinkParamsInfo].cc_info
    out = ctx.actions.declare_file("scene.json")
    ctx.actions.run(executable=ctx.executable.tool, outputs=[out], use_default_shell_env=True,
        arguments=[out.path] + [x.owner.name for x in info.linking_context.linker_inputs.to_list()])
    return [DefaultInfo(files=depset([out]))]
scene = rule(implementation=_scene, attrs={"dep":attr.label(), "tool":attr.label(executable=True, cfg="exec")})`,
			"lib/goidc/BUILD.bazel": `load("@rules_go//go:def.bzl", "go_library")
go_library(name="goidc", srcs=select({"@rules_go//go/platform:linux_amd64": ["goidc.go"]}), importpath="example.org/demo/lib/goidc",
    deps=["@com_github_google_uuid//:uuid"], visibility=["//visibility:public"])`,
			"lib/goidc/goidc.go": `package goidc
import "github.com/google/uuid"
var ID = uuid.Nil.String()
`,
			// The local rule declares @rules_go, but the upstream helper
			// indexes ctx.toolchains by its own @io_bazel_rules_go name.
			"ionic/api/ionclient/BUILD.bazel": `load(":sdk.bzl", "sdk")
sdk(name="ion_sdk_gen", visibility=["//ionic/api:__pkg__"])`,
			"ionic/api/ionclient/sdk.bzl": `load("@rules_go//go:def.bzl", "go_context")
def _sdk(ctx):
    go = go_context(ctx)
    out = ctx.actions.declare_file("sdk.go")
    ctx.actions.write(out, 'package api\nconst platform = "%s/%s"\n' % (go.env["GOOS"], go.env["GOARCH"]))
    return [DefaultInfo(files=depset([out]))]
sdk = rule(implementation=_sdk, toolchains=["@rules_go//go:toolchain"])`,
			// Loading a library for the generator also declares its sibling
			// tests. Those tests must not add actions to the Vitest graph.
			"ionic/api/BUILD.bazel": `load("@rules_go//go:def.bzl", "go_library", "go_test")
go_library(name="api", srcs=["api.go", "//ionic/api/ionclient:ion_sdk_gen"], importpath="example.org/demo/api",
    deps=["//lib/goidc:goidc"], visibility=["//visibility:public"])
go_test(name="api_test", srcs=["api_test.go"], embed=[":api"], shard_count=4)`,
			"ionic/api/api_test.go": "package api\n",
			"ionic/api/api.go": `package api
import "example.org/demo/lib/goidc"
var Version = "3.1.0-" + goidc.ID + "-" + platform
`,
			"case0.test.js": `test("generated inputs", () => {
    expect(require("./schema.json")).toEqual({openapi:"3.1.0-00000000-0000-0000-0000-000000000000-linux/amd64"});
    expect(require("./architect/processors/step_scene/scene.json")).toEqual({parts:["geometry", "mesh"]});
});`,
		})
		return dir
	}
	// Compare the pure-Go path to Bazel without a compiler. Bazel eagerly
	// fetches the LLVM source distribution if its registration is present.
	ref := checkout(false)
	flags := []string{"--jobs=8", "--repo_env=BAZEL_DO_NOT_DETECT_CPP_TOOLCHAIN=1",
		"--spawn_strategy=processwrapper-sandbox", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}
	flags = append(flags, gazelleRepoFlags...)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", append(flags, p.targets...)...)...)
	p.src = goGenerator.src
	p.count += 410 // Python tool and scene, generated SDK source, pure-Go generator, schema and two additional libraries
	products := func(dir, tool string) map[string]fingerprint {
		t.Helper()
		files := p.products(t, filepath.Join(dir, tool+"-bin"))
		// The link action consumes package_metadata's unconfigured JSON.
		const subdir = "fastbuild-noconfig/bin"
		meta := p.scan(t, filepath.Join(dir, tool+"-out", subdir), dir)
		if len(meta) != 1 {
			t.Fatalf("expected one metadata product: %v", meta)
		}
		for name, file := range meta {
			files[filepath.Join(subdir, name)] = file
		}
		return files
	}
	want := products(ref, "bazel")
	local := t.TempDir()
	proxy := filepath.Join(t.TempDir(), "proxy")
	targets := append([]string{"--repository_disable_download", "--jobs=8"}, p.targets...)
	for _, version := range []string{"9.3.3", ""} {
		t.Setenv("USE_BAZEL_VERSION", version)
		if version == "" {
			if err := os.Symlink(strings.TrimPrefix(os.Getenv("GO_MODULE_PROXY"), "file://"), proxy); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOPROXY", "file://"+proxy)
			t.Setenv("GO_REPOSITORY_USE_HOST_CACHE", "0")
			t.Setenv("GO_REPOSITORY_USE_HOST_MODCACHE", "0")
			t.Setenv("TMPDIR", t.TempDir())
		}
		dir := checkout(true)
		s.testVitest(t, dir, local, targets)
		if version != "" {
			compareProducts(t, want, products(dir, "fazel"))
			// Prime the separate build graph with the test's action results.
			if st := s.build(t, dir, local, targets...); st.Executed != 0 || st.Restored != 170 {
				t.Fatalf("build after test: %+v", st)
			}
			t.Run("fresh worker without Go SDK", func(t *testing.T) {
				remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
				defer remote.Close()
				omitDistFiles(t, "go1.27.4.linux-amd64.tar.gz", "")
				fresh := checkout(true)
				st := s.build(t, fresh, t.TempDir(), append([]string{"--remote-cache=" + remote.URL}, targets...)...)
				if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 170 {
					t.Fatalf("fresh worker: %+v", st)
				}
				compareProducts(t, want, products(fresh, "fazel"))
				t.Logf("%d products matched Bazel after HTTP restoration: %+v", len(want), st)
			})
		} else {
			// Discard the only module proxy after Gazelle's private module
			// cache has gone away. A different graph must reuse the import.
			if dirs, err := filepath.Glob(filepath.Join(os.TempDir(), "fazel-repo-*")); err != nil || len(dirs) != 0 {
				t.Fatalf("repository scratch directories left after analysis: %v %v", dirs, err)
			}
			if err := os.Remove(proxy); err != nil {
				t.Fatal(err)
			}
			st := s.build(t, dir, local, targets...)
			if st.Hit || st.Evaluations == 0 || st.Executed != 0 || st.Restored == 0 {
				t.Fatalf("offline build after test: %+v", st)
			}
			t.Logf("reused Gazelle import without module proxy: %+v", st)
		}
		// Probe and then require the very same configured toolchain.
		writeWorkspace(t, dir, map[string]string{
			"required/BUILD": `load(":defs.bzl", "probe", "require")
probe(name="optional")
require(name="mandatory", dep=":optional")`,
			"required/defs.bzl": `cc = Label("@bazel_tools//tools/cpp:toolchain_type")
def _probe(ctx):
    if ctx.toolchains[cc] != None:
        fail("unexpected compiler")
probe = rule(implementation=_probe, toolchains=[config_common.toolchain_type(cc, mandatory=False)])
require = rule(implementation=_probe, attrs={"dep":attr.label()}, toolchains=[cc])`,
		})
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "--repository_disable_download", "//required:mandatory")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("linux_x86_64_cc_toolchain:")) {
			t.Fatalf("expected mandatory LLVM diagnostic: %v %s", err, log)
		}
	}
	t.Logf("eight Vitest cases passed in both modes; %d products matched Bazel 9", len(want))
}

func editGoAPI(t testing.TB, dir string) {
	editArchiveSource(t, filepath.Join(dir, "ionic/api/api.go"), `"3.1.0"`, `"3.1.1"`)
}

func BenchmarkGoGenerator(b *testing.B) {
	goWorkspace(b)
	benchmarkProjects(b, []project{goGenerator}, `- Reproduce with `+"`./scripts/benchmark.sh --go-generator 3`"+`. A small Go API library
  supplies the version printed by a Go binary that a genrule runs to create
  schema.json. Products include the builder, standard library and tool links.
- Eight jobs and offline inputs. Bazel runs in batch mode with a pre-extracted
  installation and processwrapper-sandbox so the Go builder sees only declared
  SDK sources. Tool order alternates. Checkout and verification are untimed.
- Cold caches start empty. The same checkout and source edit reuse the original
  workspace. The fresh checkout shares disk caches. The HTTP worker has empty
  disk caches and a separately primed loopback server.
- Bazel caches six spawns on disk and HTTP. Fazel caches nine actions including
  the package list and two links. Changing the API version from 3.1.0 to 3.1.1
  must rerun two compiles, the link and the generator and change schema.json.
`)
}

// Isolate repository setup from compiling the Go builder and standard
// library. Load the generated version file and consume a real SDK member.
func BenchmarkGoSDK(b *testing.B) {
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	benchmarkBuild(b, project{name: b.Name(), targets: []string{"//:version"}, count: 1}, func(dir string) {
		writeWorkspace(b, dir, map[string]string{
			"MODULE.bazel": "module(name=\"demo\")\n" + goGeneratorModule(b, dir),
			"BUILD": `load("@go_sdk//:version.bzl", "MAJOR_VERSION", "MINOR_VERSION", "PATCH_VERSION")
genrule(name="version", srcs=["@go_sdk//:lib/wasm/wasm_exec.js"], outs=["version.txt"],
        cmd="echo %s.%s.%s > $@ && cat $< >> $@" % (MAJOR_VERSION, MINOR_VERSION, PATCH_VERSION))`,
		})
	})
}

// Load the actual go_library emitted by Gazelle without compiling the
// standard library. Compare GoInfo's import path and ordered source list.
func BenchmarkGazelleRepository(b *testing.B) {
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	b.Setenv("GO_REPOSITORY_USE_HOST_CACHE", "0")
	b.Setenv("GO_REPOSITORY_USE_HOST_MODCACHE", "0")
	b.Setenv("GOPROXY", os.Getenv("GO_MODULE_PROXY"))
	benchmarkBuild(b, project{name: b.Name(), targets: []string{"//:inspect"}, count: 1}, func(dir string) {
		writeWorkspace(b, dir, map[string]string{
			"MODULE.bazel": "module(name=\"demo\")\n" + goGeneratorModule(b, dir) + gazelleModule + `
bazel_dep(name="protobuf", version="36.2")
bazel_dep(name="rules_python", version="2.5.2")
bazel_dep(name="bazel_lib", version="3.7.0")`,
			"go.mod": uuidMod,
			"go.sum": uuidSum,
			"BUILD": `load(":inspect.bzl", "inspect")
inspect(name="inspect", dep="@com_github_google_uuid//:uuid")`,
			"inspect.bzl": `load("@rules_go//go:def.bzl", "GoInfo")
def _impl(ctx):
    info = ctx.attr.dep[GoInfo]
    out = ctx.actions.declare_file("package.txt")
    ctx.actions.write(out, info.importpath + "\n" + "\n".join([s.path for s in info.srcs]))
    return [DefaultInfo(files=depset([out]))]
inspect = rule(implementation=_impl, attrs={"dep":attr.label(providers=[GoInfo])})`,
		})
	})
}

// Many small BUILD packages import the same upstream rules. Request only
// GoInfo to isolate loading and configured analysis from compiler time.
func BenchmarkGoPackages(b *testing.B) {
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	benchmarkBuild(b, project{name: b.Name(), targets: []string{"//:inspect"}, count: 1}, func(dir string) {
		files := map[string]string{
			"MODULE.bazel": "module(name=\"demo\")\n" + goGeneratorModule(b, dir) + `
bazel_dep(name="protobuf", version="36.2")
bazel_dep(name="rules_python", version="2.5.2")
bazel_dep(name="bazel_lib", version="3.7.0")`,
			"inspect.bzl": `load("@rules_go//go:def.bzl", "GoInfo")
def _impl(ctx):
    out = ctx.actions.declare_file("packages.txt")
    lines = [dep[GoInfo].importpath + ":" + dep[GoInfo].srcs[0].path for dep in ctx.attr.deps]
    ctx.actions.write(out, "\n".join(lines))
    return [DefaultInfo(files=depset([out]))]
inspect = rule(implementation=_impl, attrs={"deps":attr.label_list(providers=[GoInfo])})`,
		}
		var deps []string
		for i := range 128 {
			pkg := fmt.Sprintf("services/pkg%03d", i)
			files[pkg+"/BUILD"] = fmt.Sprintf(`load("@rules_go//go:def.bzl", "go_library")
go_library(name="lib", srcs=glob(["*.go"]), importpath="example.org/%s", visibility=["//visibility:public"])`, pkg)
			files[pkg+"/lib.go"] = "package lib\n"
			deps = append(deps, `"//`+pkg+`:lib"`)
		}
		files["BUILD"] = `load(":inspect.bzl", "inspect")
inspect(name="inspect", deps=[` + strings.Join(deps, ",") + `])`
		writeWorkspace(b, dir, files)
	})
}

func TestGoGenerator(t *testing.T) {
	s := setup(t)
	goWorkspace(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := goGenerator
	ref := p.checkout(t)
	// Local unsandboxed Bazel sees excluded SDK test sources. Isolate
	// actions so both builders compile exactly the declared standard library.
	root := t.TempDir()
	bazel := func(command, target string) {
		t.Helper()
		args := bazel9Args(root, command, "--spawn_strategy=processwrapper-sandbox",
			"--jobs=8", "--shell_executable="+os.Getenv("EXAMPLES_SHELL"), target)
		run(t, ref, os.Getenv("BAZEL_9"), args...)
	}
	build := func() map[string]fingerprint {
		t.Helper()
		bazel("build", "//:schema")
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	editGoAPI(t, ref)
	editGoAPI(t, dir)
	edited := build()
	if edited["schema.json"] == want["schema.json"] {
		t.Fatal("Go library edit did not reach generated schema")
	}
	t.Run("verify deferred SDK on first miss", func(t *testing.T) {
		const archive = "go1.27.4.linux-amd64.tar.gz"
		omitDistFiles(t, archive, "")
		writeWorkspace(t, os.Getenv("BAZEL_DISTDIR"), map[string]string{archive: "wrong SDK"})
		cmd := exec.CommandContext(t.Context(), s.binary, append([]string{"build", "--cache-dir=" + local}, p.targets...)...)
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("checksum mismatch for "+archive)) {
			t.Fatalf("expected Go SDK pin rejection: %v %s", err, log)
		}
	})
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 4 || st.Restored != 5 {
		t.Fatalf("Go library edit after HTTP restore: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))

	// go_test joins internal and external package providers (including
	// shared runfiles) and generates its own test main. Reuse the builder.
	files := map[string]string{
		"lib/buildinfo/BUILD.bazel": `load("@rules_go//go:def.bzl", "go_library", "go_test")
go_library(name="buildinfo", srcs=["buildinfo.go"], importpath="example.org/demo/lib/buildinfo")
go_test(name="buildinfo_test", srcs=["buildinfo_test.go"], embed=[":buildinfo"], shard_count=2)`,
		"lib/buildinfo/buildinfo.go": "package buildinfo\nconst Version = \"1\"\n",
		"lib/buildinfo/buildinfo_test.go": `package buildinfo
import ("os"; "testing")
func TestVersion(t *testing.T) {
    if Version != "1" || os.Getenv("TEST_SHARD_INDEX") != "0" { t.Fatal(Version, "expected shard 0") }
}
func TestShardStatus(t *testing.T) {
    if os.Getenv("TEST_TOTAL_SHARDS") != "2" || os.Getenv("TEST_SHARD_INDEX") != "1" { t.Fatal("expected shard 1 of 2") }
    if _, err := os.Stat(os.Getenv("TEST_SHARD_STATUS_FILE")); err != nil { t.Fatal(err) }
}
`,
	}
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	const test = "//lib/buildinfo:buildinfo_test"
	bazel("test", test)
	if out := run(t, dir, s.binary, "test", "--jobs=8", "--cache-dir="+local, "--repository_disable_download", test); bytes.Count(out, []byte("PASS")) != 2 {
		t.Fatalf("go_test: %s", out)
	}
	p.count += 403 // target stdlib, support libraries, test main and binary
	compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))

	// Reuse the target stdlib for a cgo consumer. Both the C compiler and
	// cgo's header probe need the define exported through CcInfo.
	files = map[string]string{
		"cdeps/BUILD": `load("@rules_go//go:def.bzl", "go_binary")
load("@rules_cc//cc:cc_library.bzl", "cc_library")
cc_library(name="addition", srcs=["sum.c"], hdrs=["sum.h"], defines=["OFFSET=1"])
go_binary(name="demo", srcs=["main.go"], cgo=True, cdeps=[":addition"])`,
		"cdeps/main.go": `package main
// #include "cdeps/sum.h"
import "C"
import "fmt"
func main() { fmt.Println(C.sum(23, 18)) }
`,
		"cdeps/sum.h": "#ifndef OFFSET\n#error needs OFFSET\n#endif\nint sum(int a, int b);\n",
		"cdeps/sum.c": "#include \"sum.h\"\nint sum(int a, int b) { return a+b+OFFSET; }\n",
	}
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	const cgo = "//cdeps:demo"
	bazel("build", cgo)
	if out := run(t, dir, s.binary, "run", "--jobs=8", "--cache-dir="+local, "--repository_disable_download", cgo); string(out) != "42\n" {
		t.Fatalf("cgo binary: %s", out)
	}
	p.count += 10 // C object and libraries, Go compilation, cgo tree and binary
	compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
}

// Exercise the upstream SDK rule, including its patch helper and version
// detection, without depending on a 67 MiB download in the Nix sandbox.
func TestGoSDKDownload(t *testing.T) {
	dir := t.TempDir()
	const archive = "go1.27.4.linux-amd64.tar.gz"
	omitDistFiles(t, archive, "")
	writeArchive(t, dir, "sdk.tar", map[string]string{
		"go/VERSION":                      "go1.27.4\ntime 2026-12-01T00:00:00Z\n",
		"go/lib/wasm/wasm_exec.js":        "globalThis.Go = class {};\n",
		"go/lib/time/zoneinfo.zip":        "",
		"go/bin/go":                       "",
		"go/bin/gofmt":                    "",
		"go/pkg/include/textflag.h":       "",
		"go/pkg/tool/linux_amd64/compile": "",
		"go/src/runtime/runtime.go":       "package runtime\n",
	})
	raw, err := os.ReadFile(filepath.Join(dir, "sdk.tar"))
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	var indexes, mirrors, requests atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Host + r.URL.RequestURI() {
		case "go.dev/dl/?mode=json&include=all":
			if indexes.Add(1) == 1 {
				// The extension tolerates this failure. The repository
				// must retry the index before downloading the archive.
				fmt.Fprint(w, `{"error":"temporary proxy failure"}`)
				return
			}
			fmt.Fprintf(w, `[{"version":"go1.27.4","files":[{"kind":"archive","os":"linux","arch":"amd64","filename":%q,"sha256":"%x"}]}]`, archive, sha256.Sum256(data.Bytes()))
		case "github.com/example/sdk/releases/download/v1/" + archive:
			mirrors.Add(1)
			http.Error(w, "mirror unavailable", http.StatusServiceUnavailable)
		case "dl.google.com/go/" + archive:
			if mirrors.Load() != requests.Load()+1 {
				t.Error("expected the SDK mirror before the official distribution")
			}
			if requests.Add(1) == 1 {
				w.Write([]byte("corrupt"))
				return
			}
			w.Write(data.Bytes())
		default:
			t.Errorf("unexpected download: %s%s", r.Host, r.URL)
			http.NotFound(w, r)
		}
	}))
	useGoOrigin(t, origin)

	module := strings.Replace(goSDKModule, `version="1.27.4")`, `version="1.27.4", urls=[
    "https://github.com/example/sdk/releases/download/v1/{}",
    "https://dl.google.com/go/{}",
])`, 1)
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": "module(name=\"demo\")\n" + module + `bazel_dep(name="bazel_skylib", version="1.9.2")
bazel_dep(name="supply-chain-go", version="0.0.7")`,
		"runtime.bzl": `WASM = Label("@go_sdk//:lib/wasm/wasm_exec.js")`,
		"BUILD": `load(":runtime.bzl", "WASM")
load("@go_sdk//:version.bzl", "MAJOR_VERSION", "MINOR_VERSION", "PATCH_VERSION")
genrule(name="version", srcs=[WASM], outs=["version.txt"],
        cmd="echo %s.%s.%s > $@ && cat $< >> $@" % (MAJOR_VERSION, MINOR_VERSION, PATCH_VERSION))`,
	})
	t.Chdir(dir)
	store := cache.Store{Dir: t.TempDir()}
	opts := build.Options{Command: "build", Strategy: "local", Cleanup: "immediate", Mode: "fastbuild", Jobs: 2}
	run := func() error {
		_, err := build.Run([]string{"//:version"}, store, opts)
		return err
	}
	t.Setenv("USE_BAZEL_VERSION", "")
	opts.DisableDownloads = true
	if err := run(); err == nil || !strings.Contains(err.Error(), "missing https://go.dev/dl/?mode=json&include=all; repository downloads disabled") || indexes.Load() != 0 {
		t.Fatalf("offline without SDK facts: %v, %d index requests", err, indexes.Load())
	}
	opts.DisableDownloads = false
	if err := run(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch for "+archive) {
		t.Fatalf("corrupt SDK: %v", err)
	}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		// Reconstruct with only the verified release and cached index.
		if version != "" {
			opts.DisableDownloads = true
			if err := os.RemoveAll(filepath.Join(store.Dir, "repositories")); err != nil {
				t.Fatal(err)
			}
		}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile("fazel-bin/version.txt"); err != nil || string(got) != "1.27.4\nglobalThis.Go = class {};\n" || requests.Load() != 2 || indexes.Load() != 2 || mirrors.Load() != 2 {
			t.Fatalf("version=%q: %q (%v), %d index, %d mirror and %d SDK requests", version, got, err, indexes.Load(), mirrors.Load(), requests.Load())
		}
	}
	// An online worker should also find the cached fallback before
	// contacting the unavailable mirror during a fresh analysis.
	opts.DisableDownloads = false
	if err := os.RemoveAll(filepath.Join(store.Dir, "repositories")); err != nil {
		t.Fatal(err)
	}
	editArchiveSource(t, "BUILD", "genrule(", "# reload\ngenrule(")
	if err := run(); err != nil || mirrors.Load() != 2 || requests.Load() != 2 {
		t.Fatalf("cached fallback: %v, %d mirror and %d SDK requests", err, mirrors.Load(), requests.Load())
	}
}

func useGoOrigin(t *testing.T, origin *httptest.Server) {
	t.Helper()
	t.Cleanup(origin.Close)
	transport := origin.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, origin.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	prev := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = prev })
}

// Gazelle 0.55 derives writable cache paths from a generated go.env label.
// Its extension and repository commands must see the same private cache.
func TestGazellePrivateCache(t *testing.T) {
	s := setup(t)
	dir, local, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", scratch)
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="gazelle", version="0.55.0")
seed = use_repo_rule("//:seed.bzl", "seed")
seed(name="settings")
ext = use_extension("//:probe.bzl", "ext")
use_repo(ext, "report")`,
		"BUILD": `genrule(name="copy", srcs=["@report//:result"], outs=["out"], cmd="cat $< > $@")`,
		"seed.bzl": `def _seed(ctx):
    ctx.file("BUILD", 'exports_files(["go.env"])')
    ctx.file("go.env", "")
seed = repository_rule(implementation=_seed)`,
		"probe.bzl": `load("@gazelle//internal:env.bzl", "resolve_go_env")
load("@gazelle//internal:common.bzl", "env_execute")

def _env(ctx):
    return resolve_go_env(ctx, {"PATH": ctx.getenv("FAZEL_TOOL_PATH")}, Label("@settings//:go.env"))

def _repo(ctx):
    env = _env(ctx)
    result = ctx.execute(["bash", "-ec", 'cat "$GOCACHE/mod/data"'], environment=env)
    if result.return_code or result.stdout != "saved":
        fail("lost cache", result.stderr)
    if ctx.path(Label("@settings//:go.env")).dirname.get_child("gocache").exists:
        fail("command wrote into the shared repository")
    ctx.file("BUILD", 'exports_files(["result"])')
    ctx.file("result", result.stdout)
report = repository_rule(implementation=_repo)

def _impl(ctx):
    result = env_execute(ctx, ["bash", "-ec", """
test "$GOCACHE" = "$GOPATH/gocache"
mkdir -p "$GOCACHE/mod"
printf saved > "$GOCACHE/mod/data"
chmod 0555 "$GOCACHE/mod"
"""], environment=_env(ctx))
    if result.return_code:
        fail(result.stderr)
    report(name="report")
ext = module_extension(implementation=_impl)`,
	})
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		s.build(t, dir, local, "--repository_disable_download", "//:copy")
		if dirs, err := filepath.Glob(filepath.Join(scratch, "fazel-repo-*")); err != nil || len(dirs) != 0 {
			t.Fatalf("repository scratch left behind: %v %v", dirs, err)
		}
	}
}

// Gazelle uses asynchronous, optional downloads. A failed request leaves
// go list to retry, but successful ones must permit a shared analysis hit.
func TestGazelleGoProxy(t *testing.T) {
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	dir := t.TempDir()
	const file = "github.com/google/uuid/@v/v1.6.0.mod"
	mod, err := os.ReadFile(filepath.Join(strings.TrimPrefix(os.Getenv("GO_MODULE_PROXY"), "file://"), file))
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	useGoOrigin(t, httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "proxy.golang.org" || r.URL.RequestURI() != "/"+file {
			t.Errorf("unexpected request: %s%s", r.Host, r.URL)
			http.NotFound(w, r)
			return
		}
		if requests.Add(1) == 1 {
			fmt.Fprint(w, "<html>proxy error</html>")
			return
		}
		w.Write(mod)
	})))
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="gazelle", version="0.55.0")
ext = use_extension("//:proxy.bzl", "ext")
use_repo(ext, "report")`,
		"BUILD": `genrule(name="copy", srcs=["@report//:result"], outs=["out"], cmd="cat $< > $@")`,
		"pin":   "",
		"proxy.bzl": `load("@gazelle//internal/bzlmod:goproxy.bzl", "download_mod_files", "required_mod_file")

def _repo(ctx):
    ctx.file("BUILD", 'exports_files(["result"])')
    ctx.file("result", ctx.attr.data)
report = repository_rule(implementation=_repo, attrs={"data":attr.string()})

def _impl(ctx):
    mod = required_mod_file("github.com/google/uuid", "v1.6.0")
    pin = ctx.read(Label("//:pin"), watch="yes")
    env = {"GOPROXY": "https://proxy.golang.org,direct", "GONOPROXY": ""}
    root, sums = download_mod_files(ctx, env, {mod: pin or None})
    path = root.get_child(mod.importpath, "@v", mod.version + ".mod")
    data = ctx.read(path, watch="no") if path.exists else "fallback"
    report(name="report", data=sums.get(mod, pin) + ":" + data)
ext = module_extension(implementation=_impl)`,
	})
	t.Chdir(dir)
	store := cache.Store{Dir: t.TempDir()}
	opts := build.Options{Command: "build", Strategy: "local", Cleanup: "immediate", Mode: "fastbuild", Jobs: 2}
	check := func(want string, hit bool, count int32) {
		t.Helper()
		st, err := build.Run([]string{"//:copy"}, store, opts)
		if err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile("fazel-bin/out"); err != nil || string(data) != want || st.AnalysisHit != hit || requests.Load() != count {
			t.Fatalf("want %q hit=%t, got %q %v %+v requests=%d", want, hit, data, err, st, requests.Load())
		}
	}
	pin := cache.Digest(mod)
	want := pin + ":" + string(mod)
	check(":fallback", false, 1)
	check(want, false, 2)
	check(want, true, 2)
	opts.DisableDownloads = true
	writeWorkspace(t, dir, map[string]string{"pin": pin})
	check(want, false, 2)
	check(want, true, 2)
	bad := strings.Repeat("0", 64)
	writeWorkspace(t, dir, map[string]string{"pin": bad})
	check(bad+":fallback", false, 2)
}

const uuidSum = "github.com/google/uuid v1.6.0 h1:NIvaJDMOsjHA8n1jAhLSgzrAzy1Hgr+hNrb57e+94F0=\n"

// Gazelle wraps module_ctx in a struct and visits go.mod and its siblings.
// The synthesis step also reads files in the extension's private workspace.
func TestGoModReadWatch(t *testing.T) {
	s := setup(t)
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir, local := t.TempDir(), t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `module(name="demo")
bazel_dep(name="platforms", version="1.1.0")
deps = use_extension("//:deps.bzl", "deps")
use_repo(deps, "config")`,
			"BUILD": `genrule(name="report", srcs=["@config//:deps"], outs=["out"], cmd="cat $< > $@")`,
			"deps.bzl": `def _repo(ctx):
    ctx.file("BUILD", 'exports_files(["deps"])')
    ctx.file("deps", ctx.attr.text + ctx.read(Label("//:extra"), watch="auto"))

_config = repository_rule(implementation=_repo, attrs={"text":attr.string()})

def _impl(ctx):
    module_ctx = struct(**{k: getattr(ctx, k) for k in dir(ctx)})
    def visit_go_mod(label):
        mod = module_ctx.path(label)
        sums = mod.dirname.get_child("go.sum")
        module_ctx.watch(sums)
        copied = module_ctx.path("copy").get_child("!demo", "@v", "v1.mod")
        module_ctx.file(copied, module_ctx.read(mod, watch="yes"))
        return (module_ctx.read(str(copied.get_child()), watch="no") +
                module_ctx.read(sums, watch="no") +
                module_ctx.read(Label("//:unwatched"), watch="no"))
    _config(name="config", text=visit_go_mod(Label("//:go.mod")))

deps = module_extension(implementation=_impl)`,
			"go.mod": uuidMod, "go.sum": uuidSum, "unwatched": "a", "extra": "b",
		})
		check := func(hit bool, expected string) {
			t.Helper()
			st := s.build(t, dir, local, "//:report")
			data, err := os.ReadFile(filepath.Join(dir, "fazel-bin/out"))
			if err != nil || string(data) != expected || st.Hit != hit {
				t.Fatalf("version=%q: want %q hit=%t, got %q %+v %v", version, expected, hit, data, st, err)
			}
		}
		check(false, uuidMod+uuidSum+"ab")
		writeWorkspace(t, dir, map[string]string{"unwatched": "c"})
		if version == "" {
			check(false, uuidMod+uuidSum+"cb") // Bazel 7 implicitly watches Labels
		} else {
			check(true, uuidMod+uuidSum+"ab")
		}
		writeWorkspace(t, dir, map[string]string{"go.mod": "edited"})
		check(false, "edited"+uuidSum+"cb")
		writeWorkspace(t, dir, map[string]string{"go.sum": "sums"})
		check(false, "editedsumscb")
		writeWorkspace(t, dir, map[string]string{"extra": "d"})
		check(false, "editedsumscd")
		check(true, "editedsumscd")
		for mode, message := range map[string]string{"yes": "under working directory", "bad": "invalid watch mode"} {
			editArchiveSource(t, filepath.Join(dir, "deps.bzl"), `copied.get_child()), watch="no"`, `copied.get_child()), watch="`+mode+`"`)
			cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:report")
			cmd.Dir = dir
			if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(message)) {
				t.Fatalf("watch=%q: %s: %v", mode, log, err)
			}
			editArchiveSource(t, filepath.Join(dir, "deps.bzl"), `copied.get_child()), watch="`+mode+`"`, `copied.get_child()), watch="no"`)
		}
	}
}

// go_deps follows go.work to both modules and probes a sibling checksum
// file via path.dirname. Gazelle itself contributes another go.work.
func TestGazelleGoDeps(t *testing.T) {
	s := setup(t)
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `module(name="demo")
bazel_dep(name="gazelle", version="0.51.3")
bazel_dep(name="rules_go", version="0.65.0")
bazel_dep(name="rules_cc", version="0.2.30")
bazel_dep(name="rules_shell", version="0.10.0")
bazel_dep(name="bazel_skylib", version="1.9.2")
bazel_dep(name="package_metadata", version="0.0.7")
bazel_dep(name="platforms", version="1.1.0")
go_deps = use_extension("@gazelle//:extensions.bzl", "go_deps")
go_deps.from_file(go_work="//:go.work")
go_deps.config(go_env={"GOWORK":"off"})
use_repo(go_deps, "bazel_gazelle_go_repository_config", "com_github_google_uuid")`,
			"go.work":      "go 1.26.0\nuse (\n ./api\n ./tools\n)\n",
			"api/BUILD":    `exports_files(["go.mod", "go.sum"])`,
			"api/go.mod":   "module example.org/api\ngo 1.26.0\nrequire github.com/google/uuid v1.6.0\n",
			"api/go.sum":   uuidSum,
			"tools/BUILD":  `exports_files(["go.mod"])`,
			"tools/go.mod": "module example.org/tools\ngo 1.26.0\n",
			"BUILD": `exports_files(["go.work"])
[genrule(name="copy_" + f, srcs=["@bazel_gazelle_go_repository_config//:" + f],
         outs=["metadata/" + f], cmd="cat $< > $@")
 for f in ["config.json", "go_env.bzl", "go_tools.bzl", "WORKSPACE"]]`,
		})
		return dir
	}
	p := project{name: "Gazelle go_deps", count: 4}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		// Generated WORKSPACE entries contain version-specific canonical
		// names. Compare with each Bazel rather than rewriting its output.
		ref := checkout()
		shell := "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")
		if version == "" {
			// rules_go declares >=7.7.0; only run the Gazelle extension on 7.6.
			flags := []string{"--enable_bzlmod", "--check_bazel_compatibility=off",
				"--registry=file://" + os.Getenv("BAZEL_REGISTRY"), shell}
			for _, patches := range filepath.SplitList(os.Getenv("BAZEL_9_PATCHES")) {
				flags = append(flags, "--distdir="+patches)
			}
			s.bazel(t, ref, append(flags, "//:all")...)
		} else {
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", shell, "//:all")...)
		}
		want := p.products(t, filepath.Join(ref, "bazel-bin"))
		dir, local := checkout(), t.TempDir()
		check := func(hit bool, restored int) {
			t.Helper()
			st := s.build(t, dir, local, "--repository_disable_download", "//:all")
			if st.Hit != hit || st.Restored != restored || st.Executed+st.Restored != 4 {
				t.Fatalf("version=%q: %+v", version, st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
			t.Logf("version=%q: four Gazelle products match Bazel: %+v", version, st)
		}
		check(false, 0)
		check(true, 4)
		writeWorkspace(t, dir, map[string]string{"go.work.sum": uuidSum})
		check(false, 4)
		check(true, 4)
	}
}

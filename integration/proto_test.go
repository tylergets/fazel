package integration_test

import (
	"bytes"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fazel/internal/cache"
)

var protoProject = project{"OR-Tools 9.11 protobuf", "MODULE_ORTOOLS_SRC", protoTargets(), 292}
var descriptorProject = project{"OR-Tools 9.11 + Protobuf 36.2", "ORTOOLS_DESCRIPTORS_SRC", []string{"//:ortools"}, 55}
var pyProtoProject = project{"OR-Tools 9.11 + rules_python 2.5.2", "ORTOOLS_PYTHON_SRC", []string{"//:request"}, 105}
var pyExecProject = project{"OR-Tools 9.11 Python executables", "ORTOOLS_PYTHON_SRC", []string{"//:consumer", "//:consumer_test"}, 119}
var pyToolProject = project{"OR-Tools 9.11 Python action tool", "ORTOOLS_PYTHON_SRC", []string{"//:report"}, 111}

func editPyTool(t testing.TB, dir string) {
	t.Helper()
	editArchiveSource(t, filepath.Join(dir, "roundtrip.py"), `"roundtrip"`, `"updated"`)
}

func TestPyActionTool(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := pyToolProject
	ref := p.checkout(t)
	args := append(bazel9Args(t.TempDir(), "build", "--jobs=8", "--shell_executable="+os.Getenv("EXAMPLES_SHELL")), p.targets...)
	build := func() map[string]fingerprint {
		t.Helper()
		run(t, ref, os.Getenv("BAZEL_9"), args...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	// The script is a runfile, not an explicit input of the render action.
	editPyTool(t, ref)
	editPyTool(t, dir)
	edited := build()
	if edited["report.bin"] == want["report.bin"] {
		t.Fatal("Python runfile edit did not change the serialized request")
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 1 || st.Restored != 59 {
		t.Fatalf("expected only the Python action to rerun: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

func TestPyExecutables(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	p := pyExecProject
	oracle := p.checkout(t)
	args := append(bazel9Args(t.TempDir(), "build", "--jobs=8", "--shell_executable="+os.Getenv("EXAMPLES_SHELL")), p.targets...)
	run(t, oracle, os.Getenv("BAZEL_9"), args...)
	want := p.products(t, filepath.Join(oracle, "bazel-bin"))
	// Invoke Bazel's generated scripts with the same interpreter even in
	// the Nix sandbox, where /usr/bin/env is unavailable.
	python := os.Getenv("FAZEL_PYTHON")
	binary := run(t, oracle, python, "bazel-bin/consumer", "MathOpt model")
	test := run(t, oracle, python, "bazel-bin/consumer_test")
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	check := func() {
		t.Helper()
		shell := "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")
		if got := run(t, dir, s.binary, "run", "--cache-dir="+local, "--repository_disable_download", shell, "//:consumer", "--", "MathOpt model"); !bytes.Equal(got, binary) {
			t.Fatalf("py_binary: got %q, want %q", got, binary)
		}
		if got := run(t, dir, s.binary, "test", "--cache-dir="+local, "--repository_disable_download", shell, "//:consumer_test"); !bytes.Equal(got, test) {
			t.Fatalf("py_test: got %q, want %q", got, test)
		}
	}
	check()
	editProto(t, dir)
	editProto(t, oracle)
	run(t, oracle, os.Getenv("BAZEL_9"), args...)
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 4 || st.Restored != 64 {
		t.Fatalf("GLPK edit invalidated launchers: %+v", st)
	}
	compareProducts(t, p.products(t, filepath.Join(oracle, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	check()
}

func TestPythonInits(t *testing.T) {
	s := setup(t)
	dir := pyExecProject.checkout(t)
	writeWorkspace(t, dir, map[string]string{
		"app/BUILD": `load("@rules_python//python:py_binary.bzl", "py_binary")
py_binary(name = "probe", srcs = ["probe.py"], data = glob(["data/**"]))`,
		"app/probe.py": `from pathlib import Path
root = Path(__file__).parent
for f in sorted(root.rglob("__init__.py")):
    print(f.relative_to(root), f.read_text())
`,
		"app/data/module/__init__.py":         "# explicit",
		"app/data/module/child/code.py":       "",
		"app/data/native/extension.so":        "",
		"app/data/stubs/types.pyi":            "",
		"app/data/compiled/__init__.pyc":      "",
		"app/data/compiled/__pycache__/a.pyc": "",
	})
	run(t, dir, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//app:probe")...)
	want := run(t, dir, os.Getenv("FAZEL_PYTHON"), "bazel-bin/app/probe")
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		got := run(t, dir, s.binary, "run", "--cache-dir="+t.TempDir(), "--repository_disable_download", "//app:probe")
		if !bytes.Contains(want, []byte("data/module/child/__init__.py")) || !bytes.Equal(want, got) {
			t.Fatalf("version=%q implicit packages:\nBazel: %s\nFazel: %s", version, want, got)
		}
		// Bazel 7's tools declare the launcher maker as a C++ binary.
		// Linux needs its label during analysis, but none of its products.
		if dirs, err := filepath.Glob(filepath.Join(dir, "fazel-out/*/bin/external/bazel_tools/src/tools/launcher")); err != nil || len(dirs) != 0 {
			t.Fatalf("version=%q: unexpected native launcher outputs %v: %v", version, dirs, err)
		}
	}
}

func TestPyProto(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := pyProtoProject
	oracle := p.checkout(t)
	args := append(bazel9Args(t.TempDir(), "build", "--jobs=8", "--shell_executable="+os.Getenv("EXAMPLES_SHELL")), p.targets...)
	run(t, oracle, os.Getenv("BAZEL_9"), args...)
	want := p.products(t, filepath.Join(oracle, "bazel-bin"))
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)

	editProto(t, oracle)
	editProto(t, dir)
	run(t, oracle, os.Getenv("BAZEL_9"), args...)
	edited := p.products(t, filepath.Join(oracle, "bazel-bin"))
	for _, ext := range []string{".py", ".pyi"} {
		name := "ortools/math_opt/solvers/glpk_pb2" + ext
		if edited[name] == want[name] {
			t.Fatalf("GLPK field missing from %s", name)
		}
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 4 || st.Restored != 50 {
		t.Fatalf("GLPK edit after HTTP restore: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

func BenchmarkPyTool(b *testing.B) {
	benchmarkProjects(b, []project{pyToolProject}, `- Reproduce with `+"`./scripts/benchmark.sh --pytool 3`"+`. The [fixture](../integration/pyproto)
  runs an exec-configured py_binary in a Starlark action to serialize a
  MathOpt request. The tool uses a Nix Python runtime and 51 generated
  module/stub pairs. Compare report.bin and all 110 execution products,
  including the launcher and relative interpreter link.
- Eight jobs and offline inputs. Bazel runs in batch mode with a pre-extracted
  installation. Tool order alternates. Checkout and verification are untimed.
  The same checkout and edit reuse the cold build. A fresh checkout shares
  disk caches; the HTTP worker starts with empty disk caches and a separately
  primed loopback server.
- The Python source is a tool runfile. Changing the model name must rerun
  only the serializer and change the serialized output.
`)
}

func BenchmarkPyExec(b *testing.B) {
	benchmarkProjects(b, []project{pyExecProject}, `- Reproduce with `+"`./scripts/benchmark.sh --pyexec 3`"+`. The [fixture](../integration/pyproto)
  builds a py_binary and py_test using 51 generated Python module/stub pairs.
  The test's data dependency serializes a MathOpt SolveRequest. The benchmark
  times builds; TestPyExecutables separately runs both launchers.
- Eight jobs, offline inputs, local execution and alternating tool order. Bazel
  runs in batch mode with a pre-extracted installation. Checkout and product
  verification are untimed. Workspace-specific runfiles trees and manifests
  are excluded. Comparison includes both virtual environments, interpreter
  symlinks, bootstraps and build data.
- Cold caches start empty. The same checkout and GLPK edit reuse the cold
  workspace. A fresh checkout reuses disk; a fresh HTTP worker starts with
  empty disk caches and an independently primed loopback server.
- Bazel caches 53 spawns on disk and HTTP. Fazel caches 68 actions including
  the virtual import and launcher products. The GLPK field edit reruns three
  protoc actions and the serializer, and must change the generated type stub.
`)
}

func BenchmarkPyProto(b *testing.B) {
	benchmarkProjects(b, []project{pyProtoProject}, `- Reproduce with `+"`./scripts/benchmark.sh --pyproto 3`"+`. The [Nix fixture](../integration/proto.nix)
  derives BUILD declarations from 49 OR-Tools schemas and two well-known types.
  MathOpt reaches model.proto through a source-less library and a virtual import.
- Protobuf's Python aspect generates 51 module/stub pairs. A consumer uses
  PyInfo imports and default runfiles to serialize and parse a SolveRequest
  with Nix Python and the pinned pure Python protobuf 7.36.2 wheel.
- Eight jobs, offline inputs, local execution, alternating tool order and
  batch Bazel with a pre-extracted installation. Checkout and comparison
  are untimed. Cold starts empty. Same checkout and source edit reuse the
  original workspace. Fresh checkout reuses disk; the HTTP worker has an
  empty disk cache and an independently primed loopback server.
- Bazel caches 53 spawns and creates the virtual import internally. Fazel
  caches all 54 actions. The GLPK edit reruns three protoc actions and the
  Python consumer. The harness verifies that the GLPK type stub changes.
`)
}

func TestProtoDescriptors(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := descriptorProject
	oracle := p.checkout(t)
	bazel := os.Getenv("BAZEL_9")
	args := bazel9Args(t.TempDir(), "build", "--jobs=8", "--shell_executable="+os.Getenv("EXAMPLES_SHELL"), "//:ortools")
	build := func() map[string]fingerprint {
		t.Helper()
		run(t, oracle, bazel, args...)
		return p.products(t, filepath.Join(oracle, "bazel-bin"))
	}
	want := build()
	p.targets = p.buildArgs()
	_, _, primed := s.checkProjectCaches(t, p, want)
	dir, local := p.checkout(t), t.TempDir()
	editProto(t, oracle)
	editProto(t, dir)
	edited := build()
	if edited["ortools.pb"] == want["ortools.pb"] {
		t.Fatal("GLPK field did not reach the merged descriptor set")
	}
	// GLPK, parameters and RPC use the edited schema. The merge consumes
	// the new descriptor; the exec-configured C++ tool is unchanged.
	t.Run("edit without protobuf source archive", func(t *testing.T) {
		omitDistFiles(t, "protobuf-", ".bazel.tar.gz")
		remote := httptest.NewServer(cache.Store{Dir: primed}.Handler())
		defer remote.Close()
		st := s.build(t, dir, local, append([]string{"--remote-cache=" + remote.URL}, p.targets...)...)
		if !st.Hit || st.Evaluations != 0 || st.Executed != 4 || st.Restored != 51 {
			t.Fatalf("fresh worker schema edit: %+v", st)
		}
	})
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))

	// rpc.proto can see GLPK transitively but has no direct edge to it.
	for _, tool := range []struct {
		dir, binary string
		args        []string
	}{{oracle, bazel, args}, {dir, s.binary, append([]string{"build", "--cache-dir=" + local}, p.targets...)}} {
		editArchiveSource(t, filepath.Join(tool.dir, "ortools/math_opt/rpc.proto"), `import "ortools/math_opt/parameters.proto";`,
			"import \"ortools/math_opt/solvers/glpk.proto\";\nimport \"ortools/math_opt/parameters.proto\";")
		cmd := exec.CommandContext(t.Context(), tool.binary, tool.args...)
		cmd.Dir = tool.dir
		if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("glpk.proto is imported, but")) {
			t.Fatalf("%s: expected strict import failure, got %v: %s", tool.binary, err, out)
		}
	}
}

// Each of the 48 upstream libraries has a corresponding C++ wrapper.
// Request both: C++ generation alone doesn't build descriptor sets.
func protoTargets() []string {
	targets := []string{"//:roundtrip"}
	for _, group := range []string{
		"algorithms set_cover",
		"bop bop_parameters",
		"constraint_solver assignment search_limit demon_profiler routing_ils search_stats solver_parameters routing_enums routing_parameters",
		"glop parameters",
		"graph flow_problem",
		"gscip gscip",
		"linear_solver linear_solver",
		"math_opt callback model model_parameters model_update parameters result solution sparse_containers infeasible_subsystem rpc",
		"math_opt/solvers osqp glpk gurobi highs",
		"packing vector_bin_packing multiple_dimensions_bin_packing",
		"pdlp solve_log solvers",
		"routing/parsers capacity_planning",
		"sat sat_parameters cp_model boolean_problem",
		"scheduling jobshop_scheduling rcpsp course_scheduling",
		"service/v1 optimization",
		"service/v1/mathopt model solution result model_parameters sparse_containers parameters",
		"util optional_boolean int128",
	} {
		fields := strings.Fields(group)
		for _, name := range fields[1:] {
			stem := "//ortools/" + fields[0] + ":" + name
			targets = append(targets, stem+"_proto", stem+"_cc_proto")
		}
	}
	return targets
}

func editProto(t testing.TB, dir string) {
	t.Helper()
	file := filepath.Join(dir, "ortools/math_opt/solvers/glpk.proto")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	const message = "message GlpkParametersProto {"
	if bytes.Count(data, []byte(message)) != 1 {
		t.Fatal("expected one GlpkParametersProto declaration")
	}
	data = bytes.Replace(data, []byte(message), []byte(message+"\n  optional bool trace = 1000;"), 1)
	if err := os.WriteFile(file, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkDescriptors(b *testing.B) {
	benchmarkProjects(b, []project{descriptorProject}, `- Reproduce with `+"`./scripts/benchmark.sh --descriptors 3`"+`. Nix copies all 49
  OR-Tools 9.11 schemas and two well-known types from the protoc 36.2 ZIP.
  It generates Bazel 9 declarations from the import edges. The original
  OR-Tools BUILD files run separately in the [Bazel 7 suite](PROTO_BENCHMARKS.md).
- The upstream proto_library and proto_descriptor_set rules select protoc,
  validate its version and compile the C++ file_concat tool in exec mode.
  Comparison includes 51 descriptors, the merged ortools.pb, the validation
  output and both the object and binary for file_concat.
- Cold starts with empty action caches. Same checkout and the source edit
  reuse that workspace. Fresh checkout reuses the disk cache. Fresh worker
  has an empty local cache and a separately seeded loopback HTTP cache.
  Both tools restore all 55 actions. Adding a field to GlpkParametersProto
  reruns GLPK, parameters, RPC and the final merge.
- Both use eight jobs and offline dependencies. Bazel runs in batch mode
  with local execution, a pre-extracted installation and a Nix shell with
  grep for the compiler version check. Tool order alternates by round.
  Checkout creation and product comparisons are untimed.
`)
}

func BenchmarkProto(b *testing.B) {
	benchmarkProjects(b, []project{protoProject}, `- Build all 48 proto_library targets and all 48 cc_proto_library wrappers
  in 17 Google OR-Tools 9.11 packages. Nix copies the original schemas and
  BUILD files, supplies a root module and adds a C++ MathOpt round-trip
  consumer. The solver implementations are outside this workload.
- Both tools use rules_proto 5.3.0-21.7, rules_cc 0.0.9 and the Nix build
  of protobuf 21.12 (protoc, well-known types, headers and runtime).
- Compare 50 descriptor sets, 48 generated C++ pairs, 49 objects, 48 static
  and 48 shared libraries and the linked executable. A warm build restores
  all 244 Fazel actions. Adding a field to GlpkParametersProto reruns 13
  actions and restores 231. Compare every product against the edited build.
`)
}

func TestProtoImports(t *testing.T) {
	s := setup(t)
	p := project{"Virtual proto imports", "MODULE_PROTO_IMPORTS", []string{"//lib:cc", "//lib:api", "//lib:other", "//lib:encode"}, 13}
	module, err := os.ReadFile(filepath.Join(os.Getenv(protoProject.src), "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module),
			"lib/BUILD": `load("@rules_proto//proto:defs.bzl", "proto_library")
load("@rules_cc//cc:defs.bzl", "cc_proto_library")
load(":message.bzl", "message")
proto_library(name="leaf", srcs=["src/leaf.proto"], strip_import_prefix="src", import_prefix="wire")
proto_library(name="alias", deps=[":leaf"])
proto_library(name="api", srcs=["api.proto"], deps=[":alias"])
cc_proto_library(name="cc", deps=[":api"])
cc_proto_library(name="other", deps=[":api"])
message(name="request")
genrule(
    name="encode", srcs=[":api", ":leaf", ":request"], tools=["@com_google_protobuf//:protoc"],
    outs=["request.bin"],
    cmd="$(location @com_google_protobuf//:protoc) --encode=Api --descriptor_set_in=$(location :api):$(location :leaf) < $(location :request) > $@",
)
proto_library(name="bad", srcs=["bad.proto"], deps=[":api"])`,
			"lib/message.bzl": `def _message(ctx):
    out = ctx.actions.declare_file("request.textproto")
    msg = struct(
        tags = {7: "worker"},
        weights = (1.0, 1e6, 1e-8, -0.0),
        leaf = struct(value = "first\n\"second\"\\third"),
        unused = None,
    )
    ctx.actions.write(out, proto.encode_text(msg))
    return [DefaultInfo(files=depset([out]))]
message = rule(implementation=_message)`,
			"lib/src/leaf.proto": `syntax="proto3"; message Leaf { string value = 1; }`,
			"lib/api.proto": `syntax="proto3"; import "wire/leaf.proto";
message Api { Leaf leaf = 1; repeated double weights = 2; map<int32,string> tags = 3; }`,
			"lib/bad.proto": `syntax="proto3"; import "wire/leaf.proto"; message Bad { Leaf leaf = 1; }`,
		})
		return dir
	}
	ref := checkout()
	s.bazel(t, ref, p.bazelTargets()...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	cache := t.TempDir()
	for range 2 {
		dir := checkout()
		s.build(t, dir, cache, p.targets...)
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cache, "//lib:bad")
	cmd.Dir = checkout()
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("doesn't directly depend")) {
		t.Fatalf("expected strict import failure, got %v: %s", err, out)
	}
}

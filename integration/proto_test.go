package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var protoProject = project{"OR-Tools 9.11 protobuf", "MODULE_ORTOOLS_SRC", protoTargets(), 292}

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
	p := project{"Virtual proto imports", "MODULE_PROTO_IMPORTS", []string{"//lib:cc", "//lib:api", "//lib:other"}, 11}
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
proto_library(name="leaf", srcs=["src/leaf.proto"], strip_import_prefix="src", import_prefix="wire")
proto_library(name="alias", deps=[":leaf"])
proto_library(name="api", srcs=["api.proto"], deps=[":alias"])
cc_proto_library(name="cc", deps=[":api"])
cc_proto_library(name="other", deps=[":api"])
proto_library(name="bad", srcs=["bad.proto"], deps=[":api"])`,
			"lib/src/leaf.proto": `syntax="proto3"; message Leaf { string value = 1; }`,
			"lib/api.proto":      `syntax="proto3"; import "wire/leaf.proto"; message Api { Leaf leaf = 1; }`,
			"lib/bad.proto":      `syntax="proto3"; import "wire/leaf.proto"; message Bad { Leaf leaf = 1; }`,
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

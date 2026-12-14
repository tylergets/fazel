package integration_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

var glopProject = project{"OR-Tools 9.11 GLOP", "MODULE_GLOP_SRC",
	[]string{"//ortools/glop/samples:simple_glop_program_cc"}, 227}

func editGlop(t testing.TB, dir string) {
	t.Helper()
	path := filepath.Join(dir, "ortools/glop/samples/simple_glop_program.cc")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before := []byte("SetObjectiveCoefficient(col_x, 3)")
	if bytes.Count(data, before) != 1 {
		t.Fatal("expected one objective coefficient for x")
	}
	if err := os.WriteFile(path, bytes.Replace(data, before, []byte("SetObjectiveCoefficient(col_x, 5)"), 1), 0644); err != nil {
		t.Fatal(err)
	}
}

func checkGlop(t testing.TB, dir, bin string, edited bool) {
	t.Helper()
	out := run(t, dir, filepath.Join(bin, "ortools/glop/samples/simple_glop_program_cc"))
	value := "4"
	if edited {
		value = "6"
	}
	if !bytes.Contains(out, []byte("Optimal objective value = "+value+"\nSolution:\nx = 1\n, y = 1\n")) {
		t.Fatalf("unexpected GLOP solution: %s", out)
	}
}

func BenchmarkGlop(b *testing.B) {
	benchmarkProjects(b, []project{glopProject}, `- Build the original OR-Tools 9.11 simple_glop_program_cc example through
  its code_sample_cc macro, including the GLOP presolver and revised simplex
  implementation. Nix supplies a root module and unmodified upstream packages.
- Compile Abseil 20240722.0 and zlib 1.3.1 from the offline registry. Use
  rules_cc 0.0.9, rules_proto 6.0.0-rc1 and Nix protobuf 27.5. Both tools
  use the upstream Linux C++17 flags and Bazel's fastbuild configuration.
- Compare 209 objects, 11 copied zlib headers, three generated C++ pairs and
  the executable. Run both binaries outside the timings and check the optimum
  at x = y = 1. Changing the objective from 3x + y to 5x + y changes the
  optimum from 4 to 6, recompiles the sample and relinks (212 of 214 hits).
`)
}

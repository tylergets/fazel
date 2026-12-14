package integration_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

var cpsatProject = project{"OR-Tools 9.11 CP-SAT", "MODULE_CPSAT_SRC",
	[]string{"//ortools/sat:sat_runner"}, 333}

func editCPSAT(t testing.TB, dir string) {
	t.Helper()
	path := filepath.Join(dir, "ortools/sat/sat_runner.cc")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const line = "parameters.set_log_search_progress(true);"
	if bytes.Count(data, []byte(line)) != 1 {
		t.Fatal("expected one sat_runner parameter initialization")
	}
	data = bytes.Replace(data, []byte(line), []byte(line+"\n  parameters.set_fill_tightened_domains_in_response(true);"), 1)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

// Minimize 3x + 2y over integers in [0,4] with 2x + y >= bound.
// sat_runner uses SAT competition exit codes. Check the response protobuf
// as well: a feasible but suboptimal solution would also exit with 10.
func checkCPSAT(t testing.TB, bin string, edited bool) {
	t.Helper()
	for _, tc := range []struct {
		bound, exit int
		status      string
	}{{5, 10, "OPTIMAL"}, {13, 20, "INFEASIBLE"}} {
		dir := t.TempDir()
		model := fmt.Sprintf(`variables { domain: [0, 4] }
variables { domain: [0, 4] }
constraints { linear { vars: [0, 1] coeffs: [2, 1] domain: [%d, 14] } }
objective { vars: [0, 1] coeffs: [3, 2] }
`, tc.bound)
		if err := os.WriteFile(filepath.Join(dir, "model.pb.txt"), []byte(model), 0644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "ortools/sat/sat_runner"),
			"--input=model.pb.txt", "--output=response.txt", "--params=num_workers:1 log_search_progress:false")
		cmd.Dir = dir
		log, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.exit {
			t.Fatalf("CP-SAT bound %d: expected exit %d, got %v: %s", tc.bound, tc.exit, err, log)
		}
		response, err := os.ReadFile(filepath.Join(dir, "response.txt"))
		if err != nil || !bytes.Contains(response, []byte("status: "+tc.status+"\n")) {
			t.Fatalf("expected %s: %v\n%s", tc.status, err, response)
		}
		if tc.status == "OPTIMAL" {
			if !bytes.Contains(response, []byte("solution: 2\nsolution: 1\nobjective_value: 8\nbest_objective_bound: 8\n")) ||
				bytes.Contains(response, []byte("tightened_variables {")) != edited {
				t.Fatalf("unexpected CP-SAT result (edited=%v):\n%s", edited, response)
			}
		}
	}
}

func BenchmarkCPSAT(b *testing.B) {
	benchmarkProjects(b, []project{cpsatProject}, `- Build the upstream OR-Tools 9.11 sat_runner binary, including the CP-SAT
  solver, presolve, search and linear relaxations. Nix copies the original
  packages and supplies the root module, protoc and protobuf 27.5 runtime.
- Compile Abseil 20240722.0 and zlib 1.3.1 from the offline registry. Both
  tools use rules_cc 0.0.9, rules_proto 6.0.0-rc1 and the Linux C++17 flags.
- Compare 307 objects, seven generated C++ source/header pairs, 11 copied
  zlib headers and the linked executable. All 316 actions must hit warm.
- After every build run an integer optimization model with a unique optimum
  and a second model with no feasible solution. Check exit codes and response
  files outside the timings. The source edit enables tightened domains in
  the response and requires only the runner object and executable to rebuild.
`)
}

// Invalidate just the graph with a new BUILD comment per invocation. Keep
// the repository trees and require every action to hit the shared cache.
func BenchmarkCPSATAnalysis(b *testing.B) {
	p := cpsatProject
	current := setup(b)
	ref := p.checkout(b)
	run(b, ref, "bazel", bazelArgs(b.TempDir(), true, p.bazelTargets()...)...)
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	disk := b.TempDir()
	current.build(b, p.checkout(b), disk, p.buildArgs()...)

	benchmarkAnalysis(b, current, func(tool suite, sample int) int64 {
		dir := p.checkout(b)
		path := filepath.Join(dir, "ortools/sat/BUILD.bazel")
		data, err := os.ReadFile(path)
		if err != nil {
			b.Fatal(err)
		}
		data = fmt.Appendf(data, "\n# Analysis sample %d\n", sample)
		if err := os.WriteFile(path, data, 0644); err != nil {
			b.Fatal(err)
		}
		st := tool.build(b, dir, disk, p.buildArgs()...)
		if st.Hit || st.Executed != 0 || st.Restored != p.actions() {
			b.Fatalf("expected fresh analysis and cached actions: %+v", st)
		}
		compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
		return st.Analysis
	})
}

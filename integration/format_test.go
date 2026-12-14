package integration_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Include the formatter subprocesses, not just the launcher build. On a
// graph hit these still have to change three files in the new checkout.
func BenchmarkFormat(b *testing.B) {
	s := setup(b)
	checkout := formatterFixture(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	install, bazel := b.TempDir(), os.Getenv("BAZEL_9")
	run(b, s.repo, bazel, "--batch", "--nohome_rc", "--output_user_root="+install, "version")
	states := [...]string{"Cold", "Same workspace", "Fresh workspace", "Source edit"}
	type sample struct {
		fazel, bazel, analysis, inputs, execution, init, build []time.Duration
	}
	var rows [len(states)]sample
	order := []string{"bazel", "fazel"}
	for b.Loop() {
		var products [len(states)]map[string]fingerprint
		for _, tool := range order {
			local, program := b.TempDir(), s.binary
			profile := filepath.Join(local, "profile.gz")
			var dir, offline string
			for i, state := range states {
				if i == 0 || i == 2 {
					dir = checkout()
					if tool == "bazel" {
						offline = pinBazelTofu(b, dir)
					}
				} else if i == 1 {
					formatterInputs(b, dir, 42)
				} else {
					formatterInputs(b, dir, 43)
				}
				args := []string{"run", "--jobs=8", "--repository_disable_download", "--cache-dir=" + local, "--stats", "//:format"}
				if tool == "bazel" {
					program = bazel
					args = bazel9Args(install, "run", "--jobs=8", "--distdir="+offline, "--profile="+profile,
						"--disk_cache="+local+"/actions", "--repository_cache="+local+"/repos", "--repo_contents_cache="+local+"/contents", "//:format")
				}
				cmd := exec.CommandContext(b.Context(), program, args...)
				cmd.Dir = dir
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				start := time.Now()
				log, err := cmd.Output()
				wall := time.Since(start)
				if err != nil {
					b.Fatalf("%s %s: %v\n%s%s", tool, state, err, log, &stderr)
				}
				row := &rows[i]
				if tool == "bazel" {
					init, build := bazelPhases(b, profile)
					row.bazel = append(row.bazel, wall)
					row.init = append(row.init, init)
					row.build = append(row.build, build)
				} else {
					var st stats
					if json.Unmarshal(log, &st) != nil || st.Hit != (i > 0) || st.Executed+st.Restored != 3 ||
						i == 0 && st.Executed != 3 || i > 0 && (st.Executed != 0 || st.Evaluations != 0) {
						b.Fatalf("%s: unexpected build stats: %s", state, log)
					}
					row.fazel = append(row.fazel, wall)
					row.analysis = append(row.analysis, time.Duration(st.Analysis)*time.Microsecond)
					row.inputs = append(row.inputs, time.Duration(st.Inputs)*time.Microsecond)
					row.execution = append(row.execution, time.Duration(st.Execution)*time.Microsecond)
				}
				bin := filepath.Join(dir, tool+"-bin")
				repos := filepath.Join(local, "repositories")
				if tool == "bazel" {
					out, err := filepath.EvalSymlinks(filepath.Join(dir, "bazel-out"))
					if err != nil {
						b.Fatal(err)
					}
					repos = filepath.Join(out, "../../..", "external")
				}
				got := project{}.scanWithRepositories(b, bin, dir, repos)
				if len(got) != 3 {
					b.Fatalf("%s: expected three launcher links, got %v", tool, got)
				}
				for _, name := range []string{"fix.go", "fix.py", "fix.tf"} {
					file := filepath.Join(dir, name)
					info, err := os.Lstat(file)
					if err != nil || !info.Mode().IsRegular() {
						b.Fatalf("%s: expected regular file: %v", file, err)
					}
					data, err := os.ReadFile(file)
					if err != nil {
						b.Fatal(err)
					}
					got["workspace/"+name] = fingerprint{hash: sha256.Sum256(data), exec: info.Mode() & 0111}
				}
				if products[i] == nil {
					products[i] = got
				} else {
					compareProducts(b, products[i], got)
					compareProducts(b, got, products[i])
				}
				b.Logf("%s %s: %s, %d products", tool, state, wall, len(got))
			}
		}
		slices.Reverse(order)
	}
	var report strings.Builder
	fmt.Fprintf(&report, `# Go, Python and Terraform formatting

Medians over %d rounds, eight jobs. Wall time includes running all three
formatters. Build stages exclude the formatter processes and startup.

| State | Fazel (s) | Bazel (s) | Fazel analysis (ms) | Inputs (ms) | Execution (ms) | Bazel init + patterns (ms) | Bazel load + build (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
`, len(rows[0].fazel))
	for i, row := range rows {
		fmt.Fprintf(&report, "| %s | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f |\n", states[i],
			medianSeconds(row.fazel), medianSeconds(row.bazel), 1000*medianSeconds(row.analysis), 1000*medianSeconds(row.inputs),
			1000*medianSeconds(row.execution), 1000*medianSeconds(row.init), 1000*medianSeconds(row.build))
	}
	report.WriteString(`
The [pnpm workspace](../integration/registry_test.go) runs gofumpt 0.12.0,
Ruff 0.17.6 and OpenTofu 1.11.6 via rules_shell, rules_multitool and rules_tf.
Both tools use Nix's offline distdir. Bazel 9.3.3 runs in batch mode with
a pre-extracted installation and an extra hash for offline manifest lookup.
Fazel uses Bazel 9 names and the upstream OpenTofu checksum lookup.

Each round starts with empty per-tool disk caches. The second run resets
the inputs in place. The third starts in a new checkout with the same
caches. The fourth changes the Go return value and resets the other inputs.
Fazel must restore all three build actions and skip BUILD evaluation after
the cold run. Every run compares the formatted files and build products by
relative path, type, executable bits, SHA-256 and symlink target, excluding
runfiles and manifests. Absolute links are relative to their workspace,
output or external repository root. Tool order alternates; setup and
checks are untimed.

    ./scripts/benchmark.sh --format 3
`)
	saveReport(b, report.String())
}

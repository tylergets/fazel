package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Time just the compiler switch. Prime each binary independently so changes
// to local cache formats don't give one implementation an unprimed cache.
func BenchmarkCompilerChange(b *testing.B) {
	s := setup(b)
	checkout := patchedViteFixture(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	changed := func() string {
		dir := checkout()
		writeWorkspace(b, dir, map[string]string{"ts-version.json": `{"devDependencies":{"typescript":"5.8.2"}}`})
		return dir
	}
	oracle := changed()
	run(b, oracle, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", vitestProject.targets...)...)
	want := viteProducts(b, oracle, "bazel")
	if len(want) != 957 {
		b.Fatalf("Bazel produced %d products", len(want))
	}
	type tool struct {
		name, program, seed string
	}
	order := []tool{{"fazel", s.binary, b.TempDir()}}
	if bin := os.Getenv("FAZEL_BENCHMARK_BASELINE"); bin != "" {
		order = append(order, tool{"baseline", bin, b.TempDir()})
	}
	args := func(local string) []string {
		return append([]string{"build", "--jobs=8", "--stats", "--repository_disable_download", "--cache-dir=" + local}, vitestProject.targets...)
	}
	for _, impl := range order {
		log := run(b, checkout(), impl.program, args(impl.seed)...)
		var st stats
		if json.Unmarshal(log, &st) != nil || st.Hit || st.Executed != 198 || st.Restored != 0 {
			b.Fatalf("%s prime: %s", impl.name, log)
		}
		if err := os.RemoveAll(filepath.Join(impl.seed, "execroots")); err != nil {
			b.Fatal(err)
		}
	}
	samples := make(map[string][]time.Duration)
	for b.Loop() {
		b.StopTimer()
		for _, impl := range order {
			dir, local := changed(), filepath.Join(b.TempDir(), "cache")
			run(b, dir, "cp", "-al", impl.seed, local)
			cmd := exec.CommandContext(b.Context(), impl.program, args(local)...)
			cmd.Dir = dir
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			b.StartTimer()
			start := time.Now()
			log, err := cmd.Output()
			wall := time.Since(start)
			b.StopTimer()
			var st stats
			if err != nil || json.Unmarshal(log, &st) != nil || st.Hit || st.Executed != 5 || st.Restored != 153 {
				b.Fatalf("%s: %v\n%s%s", cmd, err, log, &stderr)
			}
			got := viteProducts(b, dir, "fazel")
			compareProducts(b, want, got)
			compareProducts(b, got, want)
			cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
			for stage, d := range map[string]time.Duration{
				"wall": wall, "cpu": cpu, "analysis": time.Duration(st.Analysis) * time.Microsecond,
				"inputs": time.Duration(st.Inputs) * time.Microsecond, "execution": time.Duration(st.Execution) * time.Microsecond,
			} {
				key := impl.name + "-" + stage + "-ms"
				samples[key] = append(samples[key], d)
			}
			b.Logf("%s: %s wall, %s CPU, %d products, %+v", impl.name, wall, cpu, len(got), st)
			for _, folder := range []string{local, dir} {
				if err := os.RemoveAll(folder); err != nil {
					b.Fatal(err)
				}
			}
		}
		slices.Reverse(order)
		b.StartTimer()
	}
	for metric, durations := range samples {
		b.ReportMetric(medianSeconds(durations)*1000, metric)
	}
}

// Keep per-invocation peak RSS as well as wall time. A fresh workspace must
// reconstruct every SDK tree; the same workspace can reuse published trees.
func BenchmarkTypeScriptSDK(b *testing.B) {
	s := setup(b)
	checkout := patchedViteFixture(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	install := b.TempDir()
	bazel := os.Getenv("BAZEL_9")
	run(b, s.repo, bazel, "--batch", "--nohome_rc", "--output_user_root="+install, "version")
	type sample struct {
		wall, rss, analysis, inputs, execution, init, build []float64
	}
	states := [...]string{"Cold", "Same workspace", "Fresh workspace", "Source edit", "Compiler change"}
	type tool struct {
		name, program string
		samples       [len(states)]sample
	}
	tools := []*tool{{name: "Bazel", program: bazel}, {name: "Fazel", program: s.binary}}
	if bin := os.Getenv("FAZEL_BENCHMARK_BASELINE"); bin != "" {
		tools = append(tools, &tool{name: "Baseline", program: bin})
	}
	order := slices.Clone(tools)
	for b.Loop() {
		var products [len(states)]map[string]fingerprint
		for _, impl := range order {
			local := b.TempDir()
			dir := checkout()
			for i, state := range states {
				if i == 2 {
					dir = checkout()
				} else if i == 3 {
					writeWorkspace(b, dir, map[string]string{"src/add.ts": "export const add = (a: number, b: number): number => a - b;\n"})
				} else if i == 4 {
					dir = checkout()
					writeWorkspace(b, dir, map[string]string{"ts-version.json": `{"devDependencies":{"typescript":"5.8.2"}}`})
				}
				row := &impl.samples[i]
				prefix := "fazel"
				args := []string{"build", "--jobs=8", "--stats", "--repository_disable_download", "--cache-dir=" + local}
				profile := filepath.Join(local, "profile.gz")
				if impl.program == bazel {
					prefix = "bazel"
					args = bazel9Args(install, "build", "--jobs=8", "--remote_download_outputs=all", "--disk_cache="+local+"/actions",
						"--repository_cache="+local+"/repos", "--repo_contents_cache="+local+"/contents", "--profile="+profile, "--repo_env=DO_NOT_TRACK=1", "--repo_env=ASPECT_TOOLS_TELEMETRY_ENDPOINT=")
				}
				cmd := exec.CommandContext(b.Context(), impl.program, append(args, vitestProject.targets...)...)
				cmd.Dir = dir
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				start := time.Now()
				log, err := cmd.Output()
				wall := time.Since(start).Seconds()
				if err != nil {
					b.Fatalf("%s: %v\n%s%s", cmd, err, log, &stderr)
				}
				rss := float64(cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss) / 1024
				row.rss = append(row.rss, rss)
				row.wall = append(row.wall, wall)
				if prefix == "bazel" {
					if i == 2 && !strings.Contains(stderr.String(), "disk cache hit") {
						b.Fatalf("expected fresh Bazel disk hits: %s", &stderr)
					}
					init, build := bazelPhases(b, profile)
					row.init = append(row.init, init.Seconds()*1000)
					row.build = append(row.build, build.Seconds()*1000)
				} else {
					var st stats
					if json.Unmarshal(log, &st) != nil || st.Hit != (i > 0 && i < 4) || st.Executed != [...]int{198, 0, 0, 2, 5}[i] || st.Restored != [...]int{0, 198, 198, 196, 153}[i] {
						b.Fatalf("%s %s: %s", impl.name, state, log)
					}
					row.analysis = append(row.analysis, float64(st.Analysis)/1000)
					row.inputs = append(row.inputs, float64(st.Inputs)/1000)
					row.execution = append(row.execution, float64(st.Execution)/1000)
				}
				got := viteProducts(b, dir, prefix)
				if expected := [...]int{3539, 3539, 3539, 3539, 957}[i]; len(got) != expected {
					b.Fatalf("%s %s: %d products, expected %d", impl.name, state, len(got), expected)
				}
				if products[i] == nil {
					products[i] = got
				} else {
					compareProducts(b, products[i], got)
					compareProducts(b, got, products[i])
				}
				b.Logf("%s %s: %.3f s, %.1f MiB, %d products", impl.name, state, wall, rss, len(got))
			}
		}
		slices.Reverse(order)
	}
	median := func(values []float64) string {
		if len(values) == 0 {
			return "—"
		}
		slices.Sort(values)
		return fmt.Sprintf("%.3f", (values[(len(values)-1)/2]+values[len(values)/2])/2)
	}
	var report strings.Builder
	fmt.Fprintf(&report, `# TypeScript 7 SDK and eight Vitest targets

Medians over %d rounds, Linux x86-64, eight jobs. RSS is the peak reported
by Linux for each command. Stages are in milliseconds; separate medians
exclude some process overhead and need not sum to wall time.

| State | Tool | Wall (s) | RSS (MiB) | Analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
`, len(tools[0].samples[0].wall))
	for i, state := range states {
		for _, impl := range tools {
			r := impl.samples[i]
			fmt.Fprintf(&report, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", state, impl.name,
				median(r.wall), median(r.rss), median(r.analysis), median(r.inputs), median(r.execution), median(r.init), median(r.build))
		}
	}
	report.WriteString(`
The [fixture](../integration/upstream_test.go) uses the TypeScript 7.0.2 SDK,
upstream ts_project, patched Vite and eight linked Vitest targets. Each tool
starts with empty repository and action caches and a populated Nix distdir.
Bazel 9.3.3 runs in batch mode with its installation pre-extracted. Tool
order reverses each round. The second build reuses the workspace; the third
uses a new checkout with the same disk caches. The fourth changes addition
to subtraction in that checkout. Fazel runs 198 actions cold, restores all
198 on both warm builds and reruns the source copy and compiler on the edit.

The final build changes only the watched compiler version to 5.8.2 in
another fresh checkout, invalidating analysis and reusing 153 of 158 actions.
Each round compares 3,539 products per TypeScript 7 build and 957 for 5.8.2
across target and execution configurations by relative path, type, executable
bits, file digest and symlink destination. Timing excludes setup, comparison
and test execution.
`)
	saveReport(b, report.String())
}

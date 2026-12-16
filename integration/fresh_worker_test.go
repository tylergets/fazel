package integration_test

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fazel/internal/cache"
)

type buildSamples map[string][]time.Duration

func (samples buildSamples) record(b *testing.B, tool string, wall time.Duration, st stats, products int) {
	b.Helper()
	for stage, d := range map[string]time.Duration{
		"wall": wall, "analysis": time.Duration(st.Analysis) * time.Microsecond,
		"inputs": time.Duration(st.Inputs) * time.Microsecond, "execution": time.Duration(st.Execution) * time.Microsecond,
	} {
		key := tool + "-" + stage + "-ms"
		samples[key] = append(samples[key], d)
	}
	b.Logf("%s: %s, %d products, %+v", tool, wall, products, st)
}

func (samples buildSamples) report(b *testing.B) {
	for key, values := range samples {
		b.ReportMetric(medianSeconds(values)*1000, key)
	}
}

// Alternate independent clients on edits that preserve all Bazel products.
// Prime each checkout first; only the build command is timed.
func (s suite) benchmarkEdits(b *testing.B, p project, want map[string]fingerprint, executions int, edit func(string, int)) {
	type client struct {
		suite
		name, dir, disk string
	}
	args := p.buildArgs()
	var clients []client
	for _, name := range []string{"fazel", "baseline"} {
		tool := s
		if name == "baseline" {
			tool.binary = os.Getenv("FAZEL_BENCHMARK_BASELINE")
			if tool.binary == "" {
				continue
			}
		}
		c := client{tool, name, p.checkout(b), b.TempDir()}
		c.build(b, c.dir, c.disk, args...)
		if st := c.build(b, c.dir, c.disk, args...); !st.Hit || st.Restored != p.actions() {
			b.Fatalf("%s warm: %+v", c.name, st)
		}
		clients = append(clients, c)
	}
	samples := buildSamples{}
	i := 0
	for b.Loop() {
		b.StopTimer()
		i++
		for _, c := range clients {
			edit(c.dir, i)
			b.StartTimer()
			start := time.Now()
			st := c.build(b, c.dir, c.disk, args...)
			wall := time.Since(start)
			b.StopTimer()
			// BUILD edits always reanalyze. The old lockfile implementation
			// also reanalyzes when an unrelated fact changes.
			reanalyze := p.name == hermeticImageProject.name
			allowMiss := c.name == "baseline" && p.src == lintProject.src
			if !allowMiss && (st.Hit == reanalyze || (st.Evaluations > 0) != reanalyze) {
				b.Fatalf("%s edit: expected reanalysis=%t, got %+v", c.name, reanalyze, st)
			}
			if st.Executed != executions || st.Restored != p.actions()-executions {
				b.Fatalf("%s edit: %+v", c.name, st)
			}
			compareProducts(b, want, p.productsWithCache(b, filepath.Join(c.dir, "fazel-bin"), c.disk))
			samples.record(b, c.name, wall, st, len(want))
		}
		slices.Reverse(clients)
		b.StartTimer()
	}
	samples.report(b)
}

// Reuse the same checkout and verify every npm member, link and launcher
// against the Bazel build after each timed command.
func BenchmarkVitestWarm(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := vitestProject
	ref := p.checkout(b)
	run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", append([]string{"--jobs=8"}, p.targets...)...)...)
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	p.targets = append([]string{"--jobs=8", "--repository_disable_download"}, p.targets...)
	s.benchmarkEdits(b, p, want, 0, func(string, int) {})
}

// Prime each server with its own binary. The client has no prior checkout,
// extracted repositories, analysis records or action results.
func BenchmarkFreshWorker(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	sdk := project{"rules_ts 3.9.2 + TypeScript 7.0.2 + Vitest", vitestProject.src, vitestProject.targets, 3539}
	for _, p := range []project{tarProject, vitestProject, linkedProject, sdk, conversionProject, ruffProject, lintProject, modernConversionProject, descriptorProject, goGenerator, otelProject, licenseWorkspace(b, 4095)} {
		b.Run(p.name, func(b *testing.B) {
			switch p.name {
			case otelProject.name:
				gazelleCaches(b, "OTEL_MODULE_PROXY")
				otelWorkspace(b)
			case goGenerator.name:
				goWorkspace(b)
			case lintProject.name:
				lintWorkspace(b)
			}
			checkout := func() string { return p.checkout(b) }
			products := func(dir, tool, local string) map[string]fingerprint {
				return p.productsWithCache(b, filepath.Join(dir, tool+"-bin"), local)
			}
			actions := p.actions()
			if p.name == sdk.name {
				checkout = patchedViteFixture(b)
				actions = 198
				products = func(dir, tool, _ string) map[string]fingerprint {
					got := viteProducts(b, dir, tool) // includes the exec-configured compiler
					if len(got) != p.count {
						b.Fatalf("%s produced %d products, want %d", tool, len(got), p.count)
					}
					return got
				}
			}
			oracle := checkout()
			args := append([]string{"--jobs=8", "--repository_disable_download"}, p.targets...)
			if p.src == conversionProject.src {
				b.Setenv("USE_BAZEL_VERSION", "7.6.0")
				run(b, oracle, "bazel", bazelArgs(b.TempDir(), true, p.bazelTargets()...)...)
				args = p.buildArgs()
			} else {
				flags := []string{"--jobs=8"}
				switch p.src {
				case goGenerator.src:
					flags = append(flags, "--spawn_strategy=processwrapper-sandbox", "--shell_executable="+os.Getenv("EXAMPLES_SHELL"))
					if p.name == otelProject.name {
						flags = append(flags, gazelleRepoFlags...)
					}
				case modernConversionProject.src:
					args = p.buildArgs()
					flags = append(flags, "--dynamic_mode=off", "--features=-supports_start_end_lib")
				case descriptorProject.src:
					args = p.buildArgs()
					flags = append(flags, "--shell_executable="+os.Getenv("EXAMPLES_SHELL"))
				}
				run(b, oracle, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", append(flags, p.targets...)...)...)
			}
			want := products(oracle, "bazel", "")
			type client struct {
				name string
				suite
				args []string
			}
			var clients []client
			for _, name := range []string{"fazel", "baseline"} {
				tool := s
				if name == "baseline" {
					tool.binary = os.Getenv("FAZEL_BENCHMARK_BASELINE")
					if tool.binary == "" {
						continue
					}
				}
				seed := b.TempDir()
				if st := tool.build(b, checkout(), seed, args...); st.Hit || st.Executed != actions {
					b.Fatalf("%s prime: %+v", name, st)
				}
				server := httptest.NewServer(cache.Store{Dir: seed}.Handler())
				defer server.Close()
				clients = append(clients, client{name, tool, append([]string{"--remote-cache=" + server.URL}, args...)})
			}
			samples := buildSamples{}
			for b.Loop() {
				b.StopTimer()
				for _, c := range clients {
					dir, local := checkout(), b.TempDir()
					b.StartTimer()
					start := time.Now()
					st := c.build(b, dir, local, c.args...)
					wall := time.Since(start)
					b.StopTimer()
					if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != actions {
						b.Fatalf("%s fresh worker: %+v", c.name, st)
					}
					compareProducts(b, want, products(dir, "fazel", local))
					samples.record(b, c.name, wall, st, len(want))
					// Keep disk use bounded for multi-gigabyte SDK trials.
					for _, tree := range []string{dir, local} {
						if err := os.RemoveAll(tree); err != nil {
							b.Fatal(err)
						}
					}
				}
				slices.Reverse(clients)
				b.StartTimer()
			}
			samples.report(b)
		})
	}
}

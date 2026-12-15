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

// Prime each server with its own binary. The client has no prior checkout,
// extracted repositories, analysis records or action results.
func BenchmarkFreshWorker(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	for _, p := range []project{tarProject, vitestProject, linkedProject, conversionProject, ruffProject, modernConversionProject, descriptorProject} {
		b.Run(p.name, func(b *testing.B) {
			oracle := p.checkout(b)
			args := append([]string{"--jobs=8", "--repository_disable_download"}, p.targets...)
			if p.src == conversionProject.src {
				b.Setenv("USE_BAZEL_VERSION", "7.6.0")
				run(b, oracle, "bazel", bazelArgs(b.TempDir(), true, p.bazelTargets()...)...)
				args = p.buildArgs()
			} else {
				flags := []string{"--jobs=8"}
				switch p.src {
				case modernConversionProject.src:
					args = p.buildArgs()
					flags = append(flags, "--dynamic_mode=off", "--features=-supports_start_end_lib")
				case descriptorProject.src:
					flags = append(flags, "--shell_executable="+os.Getenv("EXAMPLES_SHELL"))
				}
				run(b, oracle, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", append(flags, p.targets...)...)...)
			}
			want := p.products(b, filepath.Join(oracle, "bazel-bin"))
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
				if st := tool.build(b, p.checkout(b), seed, args...); st.Hit || st.Executed != p.actions() {
					b.Fatalf("%s prime: %+v", name, st)
				}
				server := httptest.NewServer(cache.Store{Dir: seed}.Handler())
				defer server.Close()
				clients = append(clients, client{name, tool, append([]string{"--remote-cache=" + server.URL}, args...)})
			}
			samples := make(map[string][]time.Duration)
			for b.Loop() {
				b.StopTimer()
				for _, c := range clients {
					dir, local := p.checkout(b), b.TempDir()
					b.StartTimer()
					start := time.Now()
					st := c.build(b, dir, local, c.args...)
					wall := time.Since(start)
					b.StopTimer()
					if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != p.actions() {
						b.Fatalf("%s fresh worker: %+v", c.name, st)
					}
					compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
					for stage, d := range map[string]time.Duration{
						"wall": wall, "analysis": time.Duration(st.Analysis) * time.Microsecond,
						"inputs": time.Duration(st.Inputs) * time.Microsecond, "execution": time.Duration(st.Execution) * time.Microsecond,
					} {
						key := c.name + "-" + stage + "-ms"
						samples[key] = append(samples[key], d)
					}
					b.Logf("%s: %s, %d products, %+v", c.name, wall, len(want), st)
				}
				slices.Reverse(clients)
				b.StartTimer()
			}
			for key, values := range samples {
				b.ReportMetric(medianSeconds(values)*1000, key)
			}
		})
	}
}

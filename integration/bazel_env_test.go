package integration_test

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fazel/internal/cache"
)

// bazel_env deliberately forces its local action to run on a cache hit.
// Include the cost of staging the Node SDK, publishing the runfiles and
// retiring the private execution tree. Check products outside the timer.
func BenchmarkBazelEnv(b *testing.B) {
	s := setup(b)
	checkout := envCheckout(b)
	type client struct {
		name, dir, disk, remote string
		suite
	}
	clients := []client{{name: "bazel", dir: checkout(), disk: b.TempDir()}}
	for _, name := range []string{"fazel", "baseline"} {
		if name == "baseline" {
			s.binary = os.Getenv("FAZEL_BENCHMARK_BASELINE")
			if s.binary == "" {
				continue
			}
		}
		disk := b.TempDir()
		server := httptest.NewServer(cache.Store{Dir: disk}.Handler())
		defer server.Close()
		clients = append(clients, client{name: name, dir: checkout(), disk: disk, remote: server.URL, suite: s})
	}
	samples := map[string][]time.Duration{}
	round := 0
	var want map[string]fingerprint
	edited := map[string]map[string]fingerprint{}
	measure := func(c client, dir, state string) {
		b.Helper()
		if state == "edit" {
			writeWorkspace(b, dir, map[string]string{"version": fmt.Sprintf("edited SDK %d\n", round)})
		}
		key := c.name + "-" + state
		add := func(stage string, elapsed time.Duration) {
			k := key + "-" + stage + "-ms"
			samples[k] = append(samples[k], elapsed)
		}
		var got map[string]fingerprint
		var wall time.Duration
		if c.name == "bazel" {
			if state == "warm" || state == "edit" {
				// The upstream launcher deletes this stamp to force revalidation.
				if err := os.Remove(filepath.Join(dir, "bazel-out/bazel_env-opt/bin/dev_all_tools")); err != nil {
					b.Fatal(err)
				}
			}
			profile := filepath.Join(c.disk, "profile.gz")
			args := bazel9Args(c.disk, "build", "--jobs=8", "--remote_download_outputs=all",
				"--profile="+profile, "--disk_cache="+c.disk+"/actions",
				"--repository_cache="+c.disk+"/repos", "--repo_contents_cache="+c.disk+"/contents")
			start := time.Now()
			run(b, dir, os.Getenv("BAZEL_9"), append(args, envTargets...)...)
			wall = time.Since(start)
			init, build := bazelPhases(b, profile)
			add("init", init)
			add("build", build)
			got = envProducts(b, dir, "bazel", c.disk)
		} else {
			args := []string{"--jobs=8", "--cleanup=immediate", "--repository_disable_download"}
			if state == "http" {
				c.disk = b.TempDir()
				args = append(args, "--remote-cache="+c.remote)
			}
			start := time.Now()
			st := c.build(b, dir, c.disk, append(args, envTargets...)...)
			wall = time.Since(start)
			cold := state == "cold"
			wantHits := 14
			if cold {
				wantHits = 0
			} else if state == "edit" {
				wantHits = 13
			}
			if st.Hit == cold || st.Executed+st.Restored != 15 || st.Restored != wantHits || !cold && st.Evaluations != 0 {
				b.Fatalf("%s: %+v", key, st)
			}
			add("analysis", time.Duration(st.Analysis)*time.Microsecond)
			add("inputs", time.Duration(st.Inputs)*time.Microsecond)
			add("execution", time.Duration(st.Execution)*time.Microsecond)
			got = envProducts(b, dir, "fazel", c.disk)
		}
		add("wall", wall)
		if state == "edit" {
			edited[c.name] = got
		} else {
			if want == nil {
				want = got // the initial Bazel build
			}
			compareProducts(b, want, got)
		}
		b.Logf("%s: %s, %d products", key, wall, len(got))
	}
	// Prime each binary independently. Cold results are single observations.
	for _, c := range clients {
		measure(c, c.dir, "cold")
	}
	for b.Loop() {
		round++
		for _, c := range clients {
			measure(c, c.dir, "warm")
			fresh := checkout()
			measure(c, fresh, "fresh")
			measure(c, fresh, "edit")
			if c.name != "bazel" {
				measure(c, checkout(), "http")
			}
		}
		for name, got := range edited {
			if name != "bazel" {
				compareProducts(b, edited["bazel"], got)
			}
		}
		slices.Reverse(clients)
	}
	for key, values := range samples {
		b.ReportMetric(medianSeconds(values)*1000, key)
	}
}

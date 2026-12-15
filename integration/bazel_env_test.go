package integration_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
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
		downloaded              *atomic.Int64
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
		handler := cache.Store{Dir: disk}.Handler()
		downloaded := new(atomic.Int64)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r)
			if r.Method == http.MethodGet {
				n, _ := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
				downloaded.Add(n)
			}
		}))
		defer server.Close()
		clients = append(clients, client{name: name, dir: checkout(), disk: disk, remote: server.URL, downloaded: downloaded, suite: s})
	}
	samples := map[string][]float64{}
	round := 0
	var want map[string]fingerprint
	edited := map[string]map[string]fingerprint{}
	measure := func(c client, dir, state string) {
		b.Helper()
		if state == "edit" {
			writeWorkspace(b, dir, map[string]string{"version": fmt.Sprintf("edited SDK %d\n", round)})
		}
		key := c.name + "-" + state
		sample := func(metric string, value float64) {
			k := key + "-" + metric
			samples[k] = append(samples[k], value)
		}
		add := func(stage string, elapsed time.Duration) {
			sample(stage+"-ms", elapsed.Seconds()*1000)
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
			args := []string{"build", "--stats", "--jobs=8", "--cleanup=immediate", "--repository_disable_download"}
			if state == "http" {
				c.disk = b.TempDir()
				args = append(args, "--remote-cache="+c.remote)
			}
			args = append(args, "--cache-dir="+c.disk)
			cmd := exec.CommandContext(b.Context(), c.binary, append(args, envTargets...)...)
			cmd.Dir = dir
			cmd.Stderr = os.Stderr
			start := time.Now()
			log, err := cmd.Output()
			wall = time.Since(start)
			var st stats
			if err != nil || json.Unmarshal(log, &st) != nil {
				b.Fatalf("%s: %v: %s", cmd, err, log)
			}
			sample("rss-MiB", float64(cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss)/1024)
			if state == "http" {
				sample("download-bytes", float64(c.downloaded.Swap(0)))
			}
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
		slices.Sort(values)
		b.ReportMetric((values[(len(values)-1)/2]+values[len(values)/2])/2, key)
	}
}

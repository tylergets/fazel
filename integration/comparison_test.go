package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"fazel/internal/cache"
)

// Bazel speaks the HTTP action-cache/CAS protocol, Fazel uses keyed records.
// Use the same loopback transport and disk storage for both.
func bazelHTTP(store cache.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := cache.Digest([]byte(r.URL.Path))
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			store.Put(key, data)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			data, ok := store.Get(key)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

type scenario struct {
	name                   string
	cold, sameWorktree     bool
	bazelArgs, fazelArgs   []string
	bazelSummary           string
	bazelTimes, fazelTimes []time.Duration
}

func bazelStartup(root string) []string {
	return []string{"--nohome_rc", "--output_user_root=" + root, "--max_idle_secs=600"}
}

func bazelArgs(root string, batch bool, flags ...string) []string {
	args := bazelStartup(root)
	if batch {
		args = append(args, "--batch")
	}
	args = append(args, "build", "--noenable_bzlmod", "--spawn_strategy=local",
		"--distdir="+os.Getenv("BAZEL_DISTDIR"), "--repository_disable_download",
		"--action_env=PATH="+os.Getenv("FAZEL_TOOL_PATH"), "--remote_download_outputs=all")
	return append(args, flags...)
}

func readOutputs(b *testing.B, dir, tool string) map[string]artifact {
	path, err := filepath.EvalSymlinks(filepath.Join(dir, tool+"-bin"))
	if err != nil {
		b.Fatal(err)
	}
	return collect(b, path)
}

// Time only the process. Reject mislabeled cache conditions before accepting
// the sample. Artifact validation is separate from the latency measurement.
func timedBuild(b *testing.B, dir, program string, args []string, bazelSummary string, cold bool, actions int) time.Duration {
	b.Helper()
	cmd := exec.CommandContext(b.Context(), program, args...)
	cmd.Dir = dir
	start := time.Now()
	log, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if err != nil {
		b.Fatalf("%s: %v\n%s", cmd, err, log)
	}
	if program == "bazel" {
		if !bytes.Contains(log, []byte(bazelSummary)) {
			b.Fatalf("expected %q, got:\n%s", bazelSummary, log)
		}
	} else {
		var st stats
		if err := json.Unmarshal(log, &st); err != nil {
			b.Fatalf("invalid Fazel stats: %v\n%s", err, log)
		}
		if cold {
			if st.Hit || st.Executed != actions {
				b.Fatalf("expected a cold build, got %+v", st)
			}
		} else if !st.Hit || st.Executed != 0 || st.Restored != actions {
			b.Fatalf("incomplete cache reuse: %+v", st)
		}
	}
	return elapsed
}

func BenchmarkComparison(b *testing.B) {
	s := setup(b)
	targets := allTargets()
	root := b.TempDir()
	bazelDisk, fazelDisk := b.TempDir(), b.TempDir()
	bazelRemote := httptest.NewServer(bazelHTTP(cache.Store{Dir: b.TempDir()}))
	defer bazelRemote.Close()
	fazelRemote := httptest.NewServer(cache.Store{Dir: b.TempDir()}.Handler())
	defer fazelRemote.Close()

	// Bazel derives a separate output base from each absolute workspace path.
	// Share the extracted installation, never a previous worktree's output base.
	bazel := func(batch bool, flags ...string) []string {
		return append(bazelArgs(root, batch, flags...), targets...)
	}
	bazelDir, fazelDir := s.checkout(b), s.checkout(b)
	defer run(b, bazelDir, "bazel", append(bazelStartup(root), "shutdown")...)
	disk := "--disk_cache=" + bazelDisk
	run(b, bazelDir, "bazel", bazel(false, disk)...)
	s.build(b, fazelDir, fazelDisk, targets...)
	remote := "--remote_cache=" + bazelRemote.URL
	run(b, s.checkout(b), "bazel", bazel(true, remote)...)
	s.build(b, s.checkout(b), b.TempDir(), append([]string{"--remote-cache=" + fazelRemote.URL, "--remote-upload"}, targets...)...)

	want := readOutputs(b, bazelDir, "bazel")
	actions := len(want) // one regular output per genrule
	if actions == 0 {
		b.Fatal("empty Bazel reference build")
	}
	cases := []*scenario{
		{name: "Fresh worktree, cold", cold: true, bazelSummary: fmt.Sprintf("%d local", actions)},
		{name: "Fresh worktree, warm disk", bazelArgs: []string{disk}, bazelSummary: fmt.Sprintf("%d disk cache hit", actions)},
		{name: "Fresh worktree, warm HTTP", bazelArgs: []string{remote}, fazelArgs: []string{"--remote-cache=" + fazelRemote.URL}, bazelSummary: fmt.Sprintf("%d remote cache hit", actions)},
		{name: "Same worktree, no changes", sameWorktree: true, bazelArgs: []string{disk}, bazelSummary: "1 process: 1 internal"},
	}
	measure := func(dir, tool, program string, args []string, c *scenario) {
		elapsed := timedBuild(b, dir, program, args, c.bazelSummary, c.cold, actions)
		if tool == "bazel" {
			c.bazelTimes = append(c.bazelTimes, elapsed)
		} else {
			c.fazelTimes = append(c.fazelTimes, elapsed)
		}
		if !reflect.DeepEqual(readOutputs(b, dir, tool), want) {
			b.Fatalf("%s: %s output differs from the reference Bazel build", c.name, tool)
		}
	}
	for b.Loop() {
		for _, c := range cases {
			bd, fd, local := bazelDir, fazelDir, fazelDisk
			if !c.sameWorktree {
				bd, fd = s.checkout(b), s.checkout(b)
			}
			if c.cold || len(c.fazelArgs) != 0 {
				local = b.TempDir()
			}
			flags := c.bazelArgs
			if c.cold {
				flags = []string{"--disk_cache=" + b.TempDir()}
			}
			baz := func() { measure(bd, "bazel", "bazel", bazel(!c.sameWorktree, flags...), c) }
			faz := func() {
				args := append([]string{"build", "--stats", "--cache-dir=" + local}, c.fazelArgs...)
				measure(fd, "fazel", s.binary, append(args, targets...), c)
			}
			if len(c.bazelTimes)%2 == 0 {
				baz()
				faz()
			} else {
				faz()
				baz()
			}
		}
	}
	writeReport(b, cases, actions)
}

func writeReport(b *testing.B, cases []*scenario, actions int) {
	cpu, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		b.Fatal(err)
	}
	_, model, _ := strings.Cut(string(cpu), "model name")
	model, _, _ = strings.Cut(model, "\n")
	bazelVersion := strings.TrimSpace(string(run(b, ".", "bazel", "--version")))
	n := len(cases[0].bazelTimes)
	var report strings.Builder
	fmt.Fprintf(&report, `# Fazel vs. Bazel

See [upstream results](UPSTREAM_BENCHMARKS.md) for C, C++ and Starlark generators.

## Compatibility suite

Measured %s UTC. Wall-clock milliseconds, %d runs per tool per scenario.
The ratio is Bazel's median divided by Fazel's median.

| Scenario | Fazel p50 | Fazel p95 | Bazel p50 | Bazel p95 | Median ratio |
| --- | ---: | ---: | ---: | ---: | ---: |
`, time.Now().UTC().Format("2006-01-02 15:04"), n)
	summary := func(samples []time.Duration) (float64, float64) {
		slices.Sort(samples)
		median := float64(samples[(n-1)/2]+samples[n/2]) / 2
		return median / 1e6, float64(samples[(95*n-1)/100]) / 1e6
	}
	for _, c := range cases {
		f50, f95 := summary(c.fazelTimes)
		b50, b95 := summary(c.bazelTimes)
		fmt.Fprintf(&report, "| %s | %.2f | %.2f | %.2f | %.2f | %.1f× |\n", c.name, f50, f95, b50, b95, b50/f50)
	}
	fmt.Fprintf(&report, `
Both tools build the same %d targets across %d fixtures, including the Python todo CLI,
JavaScript expense reporter, Ruby site generator, translation compiler, ZIP packager
and a two-department catalog. Every timed build must match
the reference Bazel build's %d regular files by path, executable bits and exact bytes.
The harness also checks the reported execution or cache hits for each scenario.

## Method

- Fresh worktrees use separate Git checkouts at one commit. Bazel runs in batch
  mode with a new JVM and output base. The small suite reuses an extracted
  installation. The large cold run includes extraction. JVM startup and analysis
  can dominate the small suite.
- Cold starts with empty build caches. Warm disk reuses Bazel's disk action cache
  and Fazel's local analysis and action caches, primed in other worktrees.
- Warm HTTP starts with empty local caches. Each tool uses its own protocol over
  loopback with disk-backed storage. All outputs are downloaded. This measures
  local HTTP overhead, not a network deployment.
- The unchanged rebuild reuses the same checkout and existing outputs.
  Bazel keeps its server running; Fazel starts a fresh process.
- Timing spans CLI launch to exit. Tool order alternates each round in the small suite.
  The large catalog runs Bazel first and reuses each cold build's cache once. Compilation
  of Fazel, Git setup, cache priming and artifact checks are excluded. OS page
  caches are not flushed. p95 uses the nearest rank.

## Environment

- %s (%s/%s, %d logical CPUs)
- %s; Fazel built with %s. Toolchains pinned by [flake.lock](../flake.lock).
- Local genrule execution with the same Nix tool path, Bzlmod disabled.

Regenerate from the repository root:

    ./scripts/benchmark.sh %d
`, len(allTargets()), len(fixtures), actions, strings.Trim(model, " \t:"), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), bazelVersion, runtime.Version(), n)
	saveReport(b, report.String())
}

func saveReport(b *testing.B, report string) {
	if path := os.Getenv("FAZEL_BENCHMARK_OUTPUT"); path != "" {
		if err := cache.WriteFile(path, []byte(report), 0644); err != nil {
			b.Fatal(err)
		}
	} else {
		b.Log(report)
	}
}

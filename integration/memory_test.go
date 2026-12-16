package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"fazel/internal/cache"
)

// A failed transfer must leave the worker able to retry the same key.
// Exercise both a known length and a chunked response through a proxy.
func TestRemoteRecordRecovery(t *testing.T) {
	want := bytes.Repeat([]byte("large analysis record\n"), 100000)
	key := cache.Key("graph", "large")
	seed := cache.Store{Dir: t.TempDir()}
	seed.Put(key, want)
	seedHandler := seed.Handler()
	for _, chunked := range []bool{false, true} {
		worker := cache.Store{Dir: t.TempDir()}
		for _, fault := range []string{"truncated", "corrupt", ""} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec := httptest.NewRecorder()
				seedHandler.ServeHTTP(rec, r)
				data := rec.Body.Bytes()
				if chunked {
					w.(http.Flusher).Flush()
				} else {
					w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				}
				switch fault {
				case "corrupt":
					data[len(data)-1] ^= 1
				case "truncated":
					data = data[:len(data)-1]
				}
				w.Write(data)
			}))
			worker.Remote = server.URL
			var digest string
			got, ok := worker.GetOutput(key, &cache.Output{Digest: &digest})
			server.Close()
			if fault != "" {
				if _, err := worker.RecordInfo(key); ok || !os.IsNotExist(err) {
					t.Fatalf("%s chunked=%v: hit=%v stat=%v", fault, chunked, ok, err)
				}
				continue
			}
			if !ok || !bytes.Equal(got, want) || digest != cache.Digest(want) {
				t.Fatalf("retry failed, chunked=%v", chunked)
			}
		}
		worker.Remote = ""
		if got, ok := worker.Get(key); !ok || !bytes.Equal(got, want) {
			t.Fatalf("offline recovery failed, chunked=%v", chunked)
		}
	}
}

// The intermediate exceeds the old 64 MiB HTTP limit. A second consumer
// exercises staging from a remotely restored file on a fresh worker.
func TestLargeRemote(t *testing.T) {
	s := setup(t)
	p := project{name: "large remote", count: 2}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"BUILD": `genrule(name="data", outs=["blob"], cmd="head -c 68157440 /dev/zero > $@; echo end >> $@")
genrule(name="check", srcs=[":data"], outs=["digest"], cmd="sha256sum $< > $@")`,
		})
		return dir
	}
	want := p.products(t, s.bazel(t, checkout(), "//:check"))
	store := cache.Store{Dir: t.TempDir()}
	writer := httptest.NewServer(store.Handler())
	defer writer.Close()
	s.build(t, checkout(), t.TempDir(), "--remote-cache="+writer.URL, "--remote-upload", "//:data")
	writer.Close()
	reader := httptest.NewServer(store.Handler())
	defer reader.Close()
	local := t.TempDir()
	dir := checkout()
	st := s.build(t, dir, local, "--remote-cache="+reader.URL, "//:check")
	if st.Executed != 1 || st.Restored != 1 {
		t.Fatalf("expected remote intermediate hit after restart: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	reader.Close()
	// Verify the existing output, then consume it again on a downstream
	// action miss. The private staged copy must be independent of the output.
	if st := s.build(t, dir, local, "//:check"); !st.Hit || st.Restored != 2 {
		t.Fatalf("warm checkout: %+v", st)
	}
	writeWorkspace(t, dir, map[string]string{"BUILD": `genrule(name="data", outs=["blob"], cmd="head -c 68157440 /dev/zero > $@; echo end >> $@")
genrule(name="check", srcs=[":data"], outs=["digest"], cmd="sha256sum $< > $@; chmod u+w $<; echo changed > $<")`})
	if st := s.build(t, dir, local, "//:check"); st.Restored != 1 || st.Executed != 1 {
		t.Fatalf("consumer edit: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	// Keep size, mode and mtime unchanged. The consumer is a cache hit,
	// but the published intermediate must still be repaired.
	blob := filepath.Join(dir, "fazel-bin/blob")
	before, err := os.Stat(blob)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blob, 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(blob, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte("bad"), 1<<25)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if err := os.Chmod(blob, 0555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(blob, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	st = s.build(t, dir, local, "//:check")
	if !st.Hit || st.Restored != 2 || st.Executed != 0 {
		t.Fatalf("expected complete local reuse: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
}

// Corruption can be discovered after the largest file has already been
// unpacked. Retry the whole group, including the zero-length sibling.
func TestGroupedRemote(t *testing.T) {
	s := setup(t)
	p := project{name: "grouped outputs", count: 4}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"BUILD": `genrule(name="data", outs=["big.a", "small.x", "empty"],
    cmd="head -c 2097152 /dev/zero > $(@D)/big.a; echo export > $(@D)/small.x; touch $(@D)/empty")
genrule(name="check", srcs=[":data"], outs=["digest"], cmd="sha256sum $(SRCS) > $@")`,
		})
		return dir
	}
	want := p.products(t, s.bazel(t, checkout(), "//:check"))
	remote := cache.Store{Dir: t.TempDir()}
	server := httptest.NewServer(remote.Handler())
	defer server.Close()
	flag := "--remote-cache=" + server.URL
	local := t.TempDir()
	s.build(t, checkout(), local, flag, "--remote-upload", "//:data")
	// Find the large action record independently of the action key.
	records, err := filepath.Glob(filepath.Join(local, "*", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	var path string
	for _, file := range records {
		if info, err := os.Stat(file); err == nil && info.Size() > 2<<20 {
			path = file
		}
	}
	if path == "" {
		t.Fatal("missing local output group")
	}
	key := filepath.Base(filepath.Dir(path)) + filepath.Base(path)
	data, ok := remote.Get(key)
	if !ok {
		t.Fatal("missing uploaded output group")
	}
	// A damaged body with its original checksum must fall back to HTTP.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte("bad"), 4096)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	dir := checkout()
	if st := s.build(t, dir, local, flag, "//:check"); st.Executed != 1 || st.Restored != 1 {
		t.Fatalf("retry and consume group: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	// Even a valid checksum cannot authorize an extra member after the
	// declared outputs. The action must execute again on a fresh worker.
	remote.Put(key, append(data, 0))
	dir = checkout()
	if st := s.build(t, dir, t.TempDir(), flag, "//:data"); st.Executed != 1 || st.Restored != 0 {
		t.Fatalf("accepted extra output: %+v", st)
	}
	delete(want, "digest")
	p.count--
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
}

// Peak memory of the Fazel process, excluding the test harness and children.
// All intermediates are consumed by the last action, so retaining their bytes
// in the scheduler would require at least 256 MiB even on a disk cache hit.
func BenchmarkMemory(b *testing.B) {
	const chunks = 128
	var rules strings.Builder
	var deps []string
	for i := range chunks {
		fmt.Fprintf(&rules, "genrule(name=\"b%d\", outs=[\"%d.dat\"], cmd=\"head -c 2097152 /dev/zero > $@\")\n", i, i)
		deps = append(deps, fmt.Sprintf(`":b%d"`, i))
	}
	fmt.Fprintf(&rules, "genrule(name=\"index\", srcs=[%s], outs=[\"sizes\"], cmd=\"wc -c $(SRCS) > $@\")\n", strings.Join(deps, ","))
	files := map[string]string{"BUILD": rules.String(), "WORKSPACE": ""}
	benchmarkFootprint(b, "//:index", chunks+1, func(dir string) {
		writeWorkspace(b, dir, files)
	})
}

// Model compiles with a large archive, a smaller export file and an empty
// metadata file. The index consumes all 128 MiB on a downstream miss.
func BenchmarkGroupedOutputs(b *testing.B) {
	var rules strings.Builder
	for i := range 4 {
		fmt.Fprintf(&rules, `genrule(name="g%[1]d", outs=["g%[1]d.a", "g%[1]d.x", "g%[1]d.imports"],
    cmd="head -c 25165824 /dev/zero > $(@D)/g%[1]d.a; head -c 8388608 /dev/zero > $(@D)/g%[1]d.x; touch $(@D)/g%[1]d.imports")
`, i)
	}
	rules.WriteString(`genrule(name="index", srcs=[":g0", ":g1", ":g2", ":g3"], outs=["sizes"], cmd="wc -c $(SRCS) > $@")`)
	benchmarkFootprint(b, "//:index", 13, func(dir string) {
		writeWorkspace(b, dir, map[string]string{"BUILD": rules.String(), "WORKSPACE": ""})
	})
}

// Invert the fan-in benchmark: 256 MiB of distinct workspace inputs, with
// small outputs. A warm action hit still requires checking all source bytes.
func BenchmarkSources(b *testing.B) {
	const chunks = 128
	var rules strings.Builder
	for i := range chunks {
		fmt.Fprintf(&rules, "genrule(name=\"b%d\", srcs=[\"%d.dat\"], outs=[\"%d.sha256\"], cmd=\"sha256sum $< > $@\")\n", i, i, i)
	}
	data := make([]byte, 2<<20)
	benchmarkFootprint(b, "//:all", chunks, func(dir string) {
		writeWorkspace(b, dir, map[string]string{"BUILD": rules.String(), "WORKSPACE": ""})
		for i := range chunks {
			data[0] = byte(i)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.dat", i)), data, 0644); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func benchmarkFootprint(b *testing.B, label string, count int, populate func(string)) {
	benchmarkBuild(b, project{name: b.Name(), targets: []string{label}, count: count}, populate)
}

func benchmarkBuild(b *testing.B, p project, populate func(string)) {
	s := setup(b)
	ref := b.TempDir()
	populate(ref)
	goRepo := p.name == "BenchmarkGazelleRepository"
	goSDK := goRepo || p.name == "BenchmarkGoSDK" || p.name == "BenchmarkGoPackages"
	if goSDK {
		flags := []string{"--jobs=8", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}
		if goRepo {
			flags = append(flags, "--repo_env=GOPROXY", "--repo_env=GO_REPOSITORY_USE_HOST_CACHE", "--repo_env=GO_REPOSITORY_USE_HOST_MODCACHE")
		}
		run(b, ref, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", append(flags, p.targets...)...)...)
		p.targets = append([]string{"--repository_disable_download"}, p.targets...)
	} else {
		run(b, ref, "bazel", bazelArgs(b.TempDir(), true, append([]string{"--jobs=8"}, p.bazelTargets()...)...)...)
	}
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	samples := map[string][]int64{}
	type tool struct{ binary, prefix string }
	tools := []tool{{s.binary, ""}}
	if baseline := os.Getenv("FAZEL_BENCHMARK_BASELINE"); baseline != "" {
		tools = append(tools, tool{baseline, "baseline-"})
	}
	measure := func(tool tool) {
		b.Helper()
		dir, disk := b.TempDir(), b.TempDir()
		populate(dir)
		tiers := []string{"cold", "warm", "fresh"}
		if p.name == "BenchmarkMemory" || p.name == "BenchmarkGroupedOutputs" {
			tiers = []string{"cold", "warm", "repeat", "edit", "fresh"}
		} else if goSDK {
			tiers = []string{"cold", "warm", "reanalysis"}
		}
		for _, tier := range tiers {
			workspace := dir
			if tier == "fresh" {
				workspace = b.TempDir()
				populate(workspace)
			}
			if tier == "edit" {
				// Force the final action to consume all intermediates again, without
				// changing the expected contents of the index.
				editArchiveSource(b, filepath.Join(dir, "BUILD"), "wc -c $(SRCS)", "LC_ALL=C wc -c $(SRCS)")
			} else if tier == "reanalysis" {
				marker := "genrule("
				if goRepo || p.name == "BenchmarkGoPackages" {
					marker = "inspect("
				}
				editArchiveSource(b, filepath.Join(dir, "BUILD"), marker, "# force reanalysis\n"+marker)
			}
			args := append([]string{"build", "--stats", "--cache-dir=" + disk, "--jobs=8"}, p.buildArgs()...)
			cmd := exec.CommandContext(b.Context(), tool.binary, args...)
			cmd.Dir = workspace
			start := time.Now()
			log, err := cmd.CombinedOutput()
			elapsed := time.Since(start)
			var st stats
			warm := tier != "cold"
			hits := p.expectedHits(warm)
			if tier == "edit" {
				hits--
			}
			if err != nil || json.Unmarshal(log, &st) != nil || st.Hit != (warm && tier != "edit" && tier != "reanalysis") || st.Restored != hits || st.Executed+st.Restored != p.actions() {
				b.Fatalf("%s: %v: %s", tier, err, log)
			}
			tier = tool.prefix + tier
			rss := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
			samples[tier+"-MiB"] = append(samples[tier+"-MiB"], rss)
			samples[tier+"-analysis-ms"] = append(samples[tier+"-analysis-ms"], st.Analysis)
			samples[tier+"-input-ms"] = append(samples[tier+"-input-ms"], st.Inputs)
			samples[tier+"-execution-ms"] = append(samples[tier+"-execution-ms"], st.Execution)
			samples[tier+"-wall-ms"] = append(samples[tier+"-wall-ms"], elapsed.Microseconds())
			compareProducts(b, want, p.products(b, filepath.Join(workspace, "fazel-bin")))
			b.Logf("%s: %.1f MiB peak RSS in %s", tier, float64(rss)/1024, elapsed)
		}
	}
	for b.Loop() {
		for _, tool := range tools {
			measure(tool)
		}
		slices.Reverse(tools)
	}
	for metric, values := range samples {
		slices.Sort(values)
		mid := float64(values[(len(values)-1)/2]+values[len(values)/2]) / 2
		if strings.HasSuffix(metric, "-MiB") {
			b.ReportMetric(mid/1024, metric)
		} else {
			b.ReportMetric(mid/1000, metric)
		}
	}
}

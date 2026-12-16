package integration_test

import (
	"bytes"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Repeated command text exceeds the HTTP entry limit unless the graph is
// compact. Keep a literal write between two batches and consume its output
// again after an offline edit, exercising both record indexes and staging.
func TestGenruleGraph(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE":    "",
		"bundle/input": "original\n",
		"bundle/write.bzl": `def _write(ctx):
    ctx.actions.write(ctx.outputs.out, "header\n" * 3000)
header = rule(implementation = _write, attrs = {"out": attr.output()})`,
		"bundle/BUILD": `load(":write.bzl", "header")
header(name = "header", out = "header.txt")
genrule(name = "seed", outs = ["one", "two"], cmd = "echo 1 > $(@D)/one; echo 2 > $(@D)/two")
[genrule(name = "p%d" % i, srcs = [":seed"], outs = ["%d.txt" % i],
    cmd = "cat $(SRCS) > $@; echo %d >> $@ # " % i + "padding" * 1300) for i in range(150)]
genrule(name = "bundle", outs = ["bundle.txt"], cmd = "cat $(SRCS) > $@",
    srcs = [":p%d" % i for i in range(75)] + [":header", "input"] + [":p%d" % i for i in range(75, 150)])`,
	}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		return dir
	}
	const target = "//bundle:bundle"
	ref, dir, local := checkout(), checkout(), t.TempDir()
	remote := smallEntryCache(t)
	s.build(t, checkout(), t.TempDir(), remote, "--remote-upload", target)
	if st := s.build(t, dir, local, remote, target); !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 153 {
		t.Fatalf("fresh worker: %+v", st)
	}
	compare(t, s.bazel(t, ref, target), dir, "bundle")
	for _, root := range []string{ref, dir} {
		editArchiveSource(t, filepath.Join(root, "bundle/input"), "original", "edited")
	}
	if st := s.build(t, dir, local, target); !st.Hit || st.Executed != 1 || st.Restored != 152 {
		t.Fatalf("offline edit: %+v", st)
	}
	compare(t, s.bazel(t, ref, target), dir, "bundle")
}

// Use the same eight-worker, paired RSS and stage measurements as the large
// file benchmarks. Each round includes cold, unchanged and fresh disk builds.
func BenchmarkCatalogFootprint(b *testing.B) {
	const departments = 1000
	benchmarkFootprint(b, "//catalog:build", departments*100+1, func(dir string) {
		run(b, "..", "python3", "scripts/generate_catalog.py", dir, "--departments", fmt.Sprint(departments))
	})
}

// BenchmarkCatalog builds 99,000 product records, 1,000 department bundles
// and the final catalog. The cold builds seed each tool's own disk cache.
func BenchmarkCatalog(b *testing.B) {
	const departments = 1000
	const outputs = departments*100 + 1
	s := setupWithCatalog(b, departments)
	root := b.TempDir()
	var report strings.Builder
	report.WriteString(`
## Large project: 100,001 targets

One sample per cell, in seconds. The [catalog generator](../scripts/generate_catalog.py)
creates 1,000 packages with 99 product CSV rules and one bundle rule each.
The final ` + "`//catalog:build`" + ` rule combines all 1,000 bundles. All 100,001
genrules are reachable and each produces one file. Every build is checked
against the cold Bazel output, including all intermediate files.

| Fresh worktree | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | ---: | ---: |
`)
	var want map[string]artifact
	for b.Loop() {
		bazelDisk, fazelDisk := b.TempDir(), b.TempDir()
		for _, warm := range []bool{false, true} {
			name, summary := "Cold", fmt.Sprintf("%d local", outputs)
			if warm {
				name, summary = "Warm disk", fmt.Sprintf("%d disk cache hit", outputs)
			}
			check := func(dir, tool string) {
				got := readOutputs(b, dir, tool)
				if len(got) != outputs || bytes.Count(got["catalog/catalog.csv"].data, []byte("\n")) != 99*departments {
					b.Fatalf("incomplete %s catalog: %d files", tool, len(got))
				}
				if want == nil {
					want = got
				} else if !reflect.DeepEqual(want, got) {
					b.Fatalf("%s %s: output differs from cold Bazel build", tool, name)
				}
			}
			bd, fd := s.checkout(b), s.checkout(b)
			bazel := bazelArgs(root, true, "--disk_cache="+bazelDisk, "--noshow_progress", "//catalog:build")
			bazelTime := timedBuild(b, bd, "bazel", bazel, summary, !warm, outputs)
			check(bd, "bazel")
			fazel := []string{"build", "--stats", "--cache-dir=" + fazelDisk, "//catalog:build"}
			fazelTime := timedBuild(b, fd, s.binary, fazel, "", !warm, outputs)
			check(fd, "fazel")
			fmt.Fprintf(&report, "| %s | %.3f | %.3f | %.2f× |\n", name, fazelTime.Seconds(), bazelTime.Seconds(), bazelTime.Seconds()/fazelTime.Seconds())
		}
	}
	saveReport(b, report.String())
}

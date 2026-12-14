package integration_test

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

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

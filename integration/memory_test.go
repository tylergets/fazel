package integration_test

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Peak memory of the Fazel process, excluding the test harness and children.
// All intermediates are consumed by the last action, so retaining their bytes
// in the scheduler would require at least 256 MiB even on a disk cache hit.
func BenchmarkMemory(b *testing.B) {
	s := setup(b)
	const chunks = 128
	var rules strings.Builder
	var deps []string
	for i := range chunks {
		fmt.Fprintf(&rules, "genrule(name=\"b%d\", outs=[\"%d.dat\"], cmd=\"head -c 2097152 /dev/zero > $@\")\n", i, i)
		deps = append(deps, fmt.Sprintf(`":b%d"`, i))
	}
	fmt.Fprintf(&rules, "genrule(name=\"index\", srcs=[%s], outs=[\"sizes\"], cmd=\"wc -c $(SRCS) > $@\")\n", strings.Join(deps, ","))
	files := map[string]string{"BUILD": rules.String(), "WORKSPACE": ""}
	ref := b.TempDir()
	writeWorkspace(b, ref, files)
	run(b, ref, "bazel", bazelArgs(b.TempDir(), true, "--jobs=8", "//:index")...)
	p := project{name: "256 MiB fan-in", count: chunks + 1}
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	var cold, warm []int64
	for b.Loop() {
		dir, disk := b.TempDir(), b.TempDir()
		writeWorkspace(b, dir, files)
		for _, tier := range []string{"cold", "warm"} {
			cmd := exec.CommandContext(b.Context(), s.binary, "build", "--stats", "--cache-dir="+disk, "-j", "8", "//:index")
			cmd.Dir = dir
			start := time.Now()
			log, err := cmd.CombinedOutput()
			elapsed := time.Since(start)
			var st stats
			if err != nil || json.Unmarshal(log, &st) != nil || (tier == "cold" && st.Executed != chunks+1) || (tier == "warm" && st.Restored != chunks+1) {
				b.Fatalf("%s: %v: %s", tier, err, log)
			}
			rss := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
			if tier == "cold" {
				cold = append(cold, rss)
			} else {
				warm = append(warm, rss)
			}
			compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
			b.Logf("%s: %.1f MiB peak RSS in %s", tier, float64(rss)/1024, elapsed)
		}
	}
	for tier, values := range map[string][]int64{"cold": cold, "warm": warm} {
		slices.Sort(values)
		mid := float64(values[(len(values)-1)/2]+values[len(values)/2]) / 2
		b.ReportMetric(mid/1024, tier+"-MiB")
	}
}

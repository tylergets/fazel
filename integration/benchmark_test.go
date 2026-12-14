package integration_test

import (
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"fazel/internal/cache"
)

// Time a new CLI process through output materialization. Creating the Git
// worktree and preparing the caches are outside the timed region.
func BenchmarkFreshWorktree(b *testing.B) {
	s := setup(b)
	targets := allTargets()
	local := b.TempDir()
	server := httptest.NewServer(cache.Store{Dir: b.TempDir()}.Handler())
	defer server.Close()
	remote := "--remote-cache=" + server.URL
	warm := s.build(b, s.checkout(b), local, append([]string{remote, "--remote-upload"}, targets...)...)
	for _, tier := range []string{"cold", "local", "remote"} {
		b.Run(tier, func(b *testing.B) {
			var elapsed []time.Duration
			for b.Loop() {
				b.StopTimer()
				dir, cacheDir, args := s.checkout(b), local, targets
				if tier != "local" {
					cacheDir = b.TempDir()
				}
				if tier == "remote" {
					args = append([]string{remote}, targets...)
				}
				b.StartTimer()
				start := time.Now()
				got := s.build(b, dir, cacheDir, args...)
				elapsed = append(elapsed, time.Since(start))
				if tier != "cold" && (!got.Hit || got.Restored != warm.Executed || got.Executed != 0) {
					b.Fatalf("incomplete %s reuse: %+v", tier, got)
				}
			}
			slices.Sort(elapsed)
			b.ReportMetric(float64(elapsed[len(elapsed)/2].Microseconds())/1000, "p50-ms")
			b.ReportMetric(float64(elapsed[(95*len(elapsed)-1)/100].Microseconds())/1000, "p95-ms")
		})
	}
}

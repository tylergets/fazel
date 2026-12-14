package build

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"time"

	"fazel/internal/cache"
)

const (
	stableStatus   = "bazel-out/stable-status.txt"
	volatileStatus = "bazel-out/volatile-status.txt"
)

func isStatusFile(name string) bool {
	return name == stableStatus || name == volatileStatus
}

// Only materialize status when a selected action or runfile actually needs
// it. bazel_lib also looks up both paths for ordinary Make substitutions.
func (e *executor) workspaceStatus() error {
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	username := os.Getenv("USER")
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	now := time.Now()
	if epoch, err := strconv.ParseInt(os.Getenv("SOURCE_DATE_EPOCH"), 10, 64); err == nil {
		now = time.Unix(epoch, 0)
	}
	stable := fmt.Appendf(nil, "BUILD_EMBED_LABEL \nBUILD_HOST %s\nBUILD_USER %s\n", host, username)
	volatile := fmt.Appendf(nil, "BUILD_TIMESTAMP %d\nFORMATTED_DATE %s\n", now.Unix(), now.UTC().Format("2006 Jan 02 15 04 05 Mon"))
	// Bazel stages the current timestamp on a miss but a change to volatile
	// status alone must not invalidate a cached action.
	e.files[stableStatus] = &artifact{mode: 0444, data: stable, digest: cache.Digest(stable)}
	e.files[volatileStatus] = &artifact{mode: 0444, data: volatile, digest: cache.Digest(nil)}
	if err := cache.WriteFile(e.outputPath(stableStatus), stable, 0444); err != nil {
		return err
	}
	return cache.WriteFile(e.outputPath(volatileStatus), volatile, 0444)
}

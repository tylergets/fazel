package build

import (
	"os"
	"syscall"

	"fazel/internal/cache"
)

func archiveDigestKey(name string, info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return cache.Key("archive-member", []any{name, stat.Dev, stat.Ino, stat.Size, stat.Mtim, stat.Ctim})
}

package cache

import (
	"os"
	"syscall"
)

// FileIdentity is a worker-local key, never a portable content digest.
// Include ctime so restoring the old mtime after an edit invalidates it.
func FileIdentity(name string, info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return Key("archive-member", []any{name, stat.Dev, stat.Ino, stat.Size, stat.Mtim, stat.Ctim})
}

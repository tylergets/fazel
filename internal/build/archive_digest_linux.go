package build

import (
	"os"
	"syscall"

	"fazel/internal/cache"
	"golang.org/x/sys/unix"
)

func archiveDigestKey(name string, info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return cache.Key("archive-member", []any{name, stat.Dev, stat.Ino, stat.Size, stat.Mtim, stat.Ctim})
}

// Clone only a locally verified archive member. FICLONE snapshots the
// open file atomically; checking that same descriptor on both sides ties
// the private copy to the digest used in the action key. Unlike a hard
// link, a tool writing its input cannot change the shared repository.
func cloneArchiveMember(f, out *os.File, memoDir string) (string, error) {
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return "", err
	}
	key, digest := archiveMemo(f.Name(), before, memoDir)
	if digest == "" {
		return "", nil
	}
	if unix.IoctlFileClone(int(out.Fd()), int(f.Fd())) == nil {
		after, err := f.Stat()
		if err == nil && archiveDigestKey(f.Name(), after) == key {
			return digest, nil
		}
	}
	// Cross-device copies, filesystems without reflinks and changed
	// identities all fall back to streaming and hashing the actual bytes.
	return "", out.Truncate(0)
}

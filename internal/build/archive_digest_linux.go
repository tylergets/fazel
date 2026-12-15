package build

import (
	"os"

	"fazel/internal/cache"
	"golang.org/x/sys/unix"
)

// Clone only locally verified inputs or outputs. FICLONE snapshots the
// open file atomically; checking that same descriptor on both sides ties
// the private copy to the digest used in the action key. Unlike a hard
// link, a tool writing its input cannot change the original file.
func cloneVerified(f, out *os.File, memoDir string, in *artifact) (string, error) {
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return "", err
	}
	var key, digest string
	if memoDir != "" {
		key, digest = archiveMemo(f.Name(), before, memoDir)
	} else if cache.FileIdentity(f.Name(), before) == in.restoreKey {
		key, digest = in.restoreKey, in.digest
	}
	if digest == "" {
		return "", nil
	}
	if unix.IoctlFileClone(int(out.Fd()), int(f.Fd())) == nil {
		after, err := f.Stat()
		if err == nil && cache.FileIdentity(f.Name(), after) == key {
			return digest, nil
		}
	}
	// Cross-device copies, filesystems without reflinks and changed
	// identities all fall back to streaming and hashing the actual bytes.
	return "", out.Truncate(0)
}

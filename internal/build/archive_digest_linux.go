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
	if cloneSnapshot(f, out, f.Name(), key) {
		return digest, nil
	}
	// Cross-device copies, filesystems without reflinks and changed
	// identities all fall back to streaming and hashing the actual bytes.
	return "", out.Truncate(0)
}

func cloneSnapshot(f, out *os.File, name, id string) bool {
	if unix.IoctlFileClone(int(out.Fd()), int(f.Fd())) != nil {
		return false
	}
	after, err := f.Stat()
	return err == nil && cache.FileIdentity(name, after) == id
}

// The tree walk recorded id before opening src. Check the cloned descriptor
// against that identity, including its ctime, before accepting this member.
func cloneTreeFile(src, dest, name, id string) error {
	f, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0555)
	if err != nil {
		return err
	}
	ok := cloneSnapshot(f, out, name, id)
	err = out.Close()
	if !ok {
		return os.ErrInvalid
	}
	return err
}

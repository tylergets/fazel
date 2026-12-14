package build

import (
	"os"

	"golang.org/x/sys/unix"
)

// Atomically swap even a non-empty directory. The caller removes the old
// output at the temporary path, including files no longer produced.
func replaceTree(tmp, dest string) error {
	return unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dest, unix.RENAME_EXCHANGE)
}

func relocateBin(public, physical, link string) error {
	if err := os.Symlink(link, physical); err != nil {
		return err
	}
	if err := replaceTree(physical, public); err != nil {
		os.Remove(physical)
		return err
	}
	return nil
}

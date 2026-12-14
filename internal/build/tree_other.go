//go:build !linux

package build

import "os"

func replaceTree(tmp, dest string) error {
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

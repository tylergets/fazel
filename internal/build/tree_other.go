//go:build !linux

package build

import "os"

func replaceTree(tmp, dest string) error {
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

func relocateBin(public, physical, link string) error {
	if err := os.Rename(public, physical); err != nil {
		return err
	}
	if err := os.Symlink(link, public); err != nil {
		os.Rename(physical, public)
		return err
	}
	return nil
}

//go:build !linux

package build

import "os"

func archiveDigestKey(string, os.FileInfo) string { return "" }

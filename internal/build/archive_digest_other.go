//go:build !linux

package build

import "os"

func archiveDigestKey(string, os.FileInfo) string { return "" }

func cloneArchiveMember(*os.File, *os.File, string) (string, error) { return "", nil }

//go:build !linux

package cache

import "os"

func FileIdentity(string, os.FileInfo) string { return "" }

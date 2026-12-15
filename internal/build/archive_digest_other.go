//go:build !linux

package build

import "os"

func cloneVerified(*os.File, *os.File, string, *artifact) (string, error) { return "", nil }

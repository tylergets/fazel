package cache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Lease the directory itself. A process exit (including a crash) releases
// the lease without a PID registry or a long-running garbage collector.
func (s Store) ExecRoot() (*os.File, error) {
	parent := filepath.Join(s.Dir, "execroots")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "run-")
	if err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	// A concurrent collector may have removed an empty directory between
	// MkdirTemp and Flock. Never use a path we no longer own.
	info, err := os.Stat(dir)
	held, statErr := f.Stat()
	if err != nil || statErr != nil || !os.SameFile(info, held) {
		f.Close()
		return nil, errors.New("execution directory disappeared during creation")
	}
	return f, nil
}

// Collect removes only retired execution trees, not cached actions, graphs
// or published outputs. A locked tree belongs to another build or collector.
func (s Store) Collect(before time.Time) (int, error) {
	parent := filepath.Join(s.Dir, "execroots")
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "run-") {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		f, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return n, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			var info os.FileInfo
			info, err = f.Stat()
			if err == nil && info.ModTime().Before(before) {
				err = os.RemoveAll(dir)
				if err == nil {
					n++
				}
			}
		}
		f.Close()
		if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
			return n, err
		}
	}
	return n, nil
}

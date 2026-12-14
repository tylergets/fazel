package build

import (
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"fazel/internal/cache"
)

// Encode a tree in sorted walk order, independent of timestamps, ownership
// and absolute paths. Size zero denotes a directory; a file stores size+1.
// Bazel normalizes generated regular files to executable outputs.
func packTree(dir string) ([]byte, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("expected directory output %s", dir)
	}
	// Size the payload once. npm trees can have several multi-megabyte
	// bundles mixed with hundreds of tiny declarations; append growth
	// would repeatedly copy all preceding bundles.
	type member struct {
		name string
		size int64
	}
	var members []member
	var total int64
	root := os.DirFS(dir)
	err = fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		var size int64
		if !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported directory output member %s", name)
			}
			size = info.Size() + 1
		}
		members = append(members, member{name, size})
		total += int64(len(name)+2*binary.MaxVarintLen64) + size
		return nil
	})
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, total)
	for _, m := range members {
		data = binary.AppendUvarint(data, uint64(len(m.name)))
		data = append(data, m.name...)
		data = binary.AppendUvarint(data, uint64(m.size))
		if m.size == 0 {
			continue
		}
		f, err := os.Open(filepath.Join(dir, m.name))
		if err != nil {
			return nil, err
		}
		// Include one spare byte to reject a file that grew after stat.
		start := len(data)
		data = data[:start+int(m.size)]
		n, err := io.ReadFull(f, data[start:])
		if err == io.ErrUnexpectedEOF || err == io.EOF {
			err = f.Chmod(0555)
		}
		f.Close()
		if err != nil {
			return nil, err
		}
		if int64(n) != m.size-1 {
			return nil, fmt.Errorf("directory member %s changed during capture", m.name)
		}
		data = data[:start+n]
	}
	return data, nil
}

// Restore only into a new directory. No member can be a link or replace
// another member, even when the cache comes from another worker.
func unpackTree(dir string, data []byte) error {
	for len(data) > 0 {
		n, k := binary.Uvarint(data)
		if k <= 0 || n > uint64(len(data)-k) {
			return fmt.Errorf("invalid tree member")
		}
		data = data[k:]
		name := string(data[:n])
		data = data[n:]
		size, k := binary.Uvarint(data)
		if k <= 0 || !fs.ValidPath(name) || name == "." || !filepath.IsLocal(name) {
			return fmt.Errorf("invalid tree path %q", name)
		}
		data = data[k:]
		dest := filepath.Join(dir, name)
		if size == 0 {
			if err := os.Mkdir(dest, 0755); err != nil {
				return err
			}
			continue
		}
		size--
		if size > uint64(len(data)) {
			return fmt.Errorf("truncated tree member %q", name)
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0555)
		if err != nil {
			return err
		}
		_, err = f.Write(data[:size])
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		data = data[size:]
	}
	return nil
}

func (e *executor) publishTree(name string, data []byte, hit bool) error {
	out := e.files[name]
	if len(out.producer.children) > 0 {
		out.mode = os.ModeDir | 0555
		if out.digest == "" {
			out.digest = cache.Digest(data)
		}
		if hit || !e.local {
			out.data = data
		}
	}
	dest := outputPath(name)
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".fazel-tree-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unpackTree(tmp, data); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		if _, statErr := os.Lstat(dest); statErr != nil {
			return err
		}
		return replaceTree(tmp, dest)
	}
	return nil
}

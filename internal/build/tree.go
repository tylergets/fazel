package build

import (
	"encoding/binary"
	"fmt"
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
	var data []byte
	root := os.DirFS(dir)
	err = fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		data = binary.AppendUvarint(data, uint64(len(name)))
		data = append(data, name...)
		if entry.IsDir() {
			data = append(data, 0)
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported directory output member %s", name)
		}
		content, err := fs.ReadFile(root, name)
		if err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(dir, name), 0555); err != nil {
			return err
		}
		data = binary.AppendUvarint(data, uint64(len(content))+1)
		data = append(data, content...)
		return nil
	})
	return data, err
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

func (e *executor) publishTree(name string, data []byte) error {
	out := e.files[name]
	if len(out.producer.children) > 0 {
		out.mode = os.ModeDir | 0555
		out.digest = cache.Digest(data)
		out.data = data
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

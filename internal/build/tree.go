package build

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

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

var treeReaders = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 128<<10) }}

// Restore only into a new directory. No member can be a link or replace
// another member, even when the cache comes from another worker.
func unpackTree(dir string, src io.Reader) error {
	r := treeReaders.Get().(*bufio.Reader)
	defer func() {
		r.Reset(nil)
		treeReaders.Put(r)
	}()
	r.Reset(src)
	for {
		n, err := binary.ReadUvarint(r)
		if err == io.EOF {
			return nil
		}
		if err != nil || n > uint64(r.Size()) {
			return fmt.Errorf("invalid tree member")
		}
		raw, err := r.Peek(int(n))
		if err != nil {
			return fmt.Errorf("truncated tree name")
		}
		name := string(raw)
		r.Discard(int(n))
		size, err := binary.ReadUvarint(r)
		if err != nil || !fs.ValidPath(name) || name == "." || !filepath.IsLocal(name) {
			return fmt.Errorf("invalid tree path %q", name)
		}
		dest := filepath.Join(dir, name)
		if size == 0 {
			if err := os.Mkdir(dest, 0755); err != nil {
				return err
			}
			continue
		}
		size--
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0555)
		if err != nil {
			return err
		}
		for size > 0 {
			chunk := int(min(size, uint64(r.Size())))
			data, readErr := r.Peek(chunk)
			if readErr != nil {
				err = fmt.Errorf("truncated tree member %q: %w", name, readErr)
				break
			}
			if _, err = f.Write(data); err != nil {
				break
			}
			r.Discard(chunk)
			size -= uint64(chunk)
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
}

// A large restored SDK can span hundreds of MiB. Remember the identities
// of its published members locally, never in the portable action record.
// Include the cache file itself so a truncated or replaced record goes
// through the usual verification and recovery path.
func (e *executor) treeStamp(dir, key string) string {
	if key == "" || !e.local {
		return ""
	}
	record, err := e.store.RecordInfo(key)
	if err != nil || !record.Mode().IsRegular() || record.Size() < cache.StreamThreshold {
		return ""
	}
	id := archiveDigestKey(key, record)
	if id == "" {
		return ""
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode() != os.ModeDir|0755 {
		return ""
	}
	// Rename changes the root's ctime. Below it, check the complete sorted
	// set of paths, types, modes and identities, including empty directories.
	ids := []string{id}
	err = fs.WalkDir(os.DirFS(dir), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode() != 0555 && info.Mode() != os.ModeDir|0755 {
			return fs.ErrInvalid
		}
		ids = append(ids, archiveDigestKey(name, info))
		return nil
	})
	if err != nil {
		return ""
	}
	return cache.Key("published-tree", ids)
}

func (e *executor) reuseTree(name, key string) bool {
	stamp := e.treeStamp(outputPath(name), key)
	if stamp == "" {
		return false
	}
	digest, ok := (cache.Store{Dir: e.store.Dir}).Get(stamp)
	if !ok || len(digest) != 64 {
		return false
	}
	out := e.files[name]
	out.mode, out.digest, out.treeKey = os.ModeDir|0555, string(digest), key
	return true
}

func (e *executor) restoreTree(name, key string, store cache.Store, dest *cache.Output) (bool, error) {
	if e.existing && e.reuseTree(name, key) {
		return true, nil
	}
	var tmp string
	if e.local {
		dest.Unpack = func(src io.Reader) error {
			if tmp != "" {
				os.RemoveAll(tmp) // retry from the remote after a corrupt local record
			}
			var err error
			tmp, err = newTree(outputPath(name))
			if err != nil {
				return err
			}
			return unpackTree(tmp, src)
		}
	}
	data, ok := store.GetOutput(key, dest)
	if tmp != "" {
		defer os.RemoveAll(tmp)
	}
	if !ok {
		return false, nil
	}
	if data != nil {
		return true, e.publishTree(name, key, data, true)
	}
	out := e.files[name]
	out.mode, out.treeKey = os.ModeDir|0555, key
	return true, e.commitTree(tmp, name, key)
}

func newTree(dest string) (string, error) {
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, ".fazel-tree-")
}

func (e *executor) publishTree(name, key string, data []byte, hit bool) error {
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
	tmp, err := newTree(outputPath(name))
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unpackTree(tmp, bytes.NewReader(data)); err != nil {
		return err
	}
	if len(data) < cache.StreamThreshold {
		key = ""
	}
	return e.commitTree(tmp, name, key)
}

func (e *executor) commitTree(tmp, name, key string) error {
	dest := outputPath(name)
	out := e.files[name]
	if err := os.Chmod(tmp, 0755); err != nil {
		return err
	}
	if key != "" && out.digest != "" {
		// Capture identities while the directory is still private. Another
		// build can replace the public path immediately after the rename.
		if stamp := e.treeStamp(tmp, key); stamp != "" {
			cache.Store{Dir: e.store.Dir}.Put(stamp, []byte(out.digest))
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		if _, statErr := os.Lstat(dest); statErr != nil {
			return err
		}
		return replaceTree(tmp, dest)
	}
	return nil
}

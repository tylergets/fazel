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

type treeMember struct {
	name string
	size int64 // zero denotes a directory; a file stores size+1
}

// Leave each checkout copy private until every output of the action has
// been captured or verified. A cache miss discards the entire pending set.
type pendingTree struct {
	name, tmp, key string
}

type treeBatch []pendingTree

func (b treeBatch) discard() {
	for i := range b {
		b[i].discard()
	}
}

func (e *executor) publishMixed(a *action, files [][]byte, trees treeBatch, dir string) error {
	for i := range trees {
		if err := e.commitTree(&trees[i]); err != nil {
			return err
		}
	}
	return e.publish(a, files, dir)
}

func (t *pendingTree) discard() {
	if t.tmp != "" {
		os.RemoveAll(t.tmp)
		t.tmp = ""
	}
}

// The action record holds the files and a digest in each tree slot. Tree
// payloads use the single-tree streaming format, including on HTTP workers.
// Checking each digest prevents a partial upload or concurrent publisher
// from combining outputs of different executions.
func treeOutputKey(key, name string) string {
	if key == "" {
		return ""
	}
	return cache.Key("action-tree", []string{key, name})
}

func (e *executor) restoreMixed(a *action, files [][]byte, key string, store cache.Store) (bool, error) {
	trees := make(treeBatch, len(a.Trees))
	defer trees.discard()
	next := 0
	for i, name := range a.Outputs {
		if next == len(trees) || a.Trees[next] != name {
			continue
		}
		trees[next].name = name
		ok, err := e.restoreTree(&trees[next], treeOutputKey(key, name), store)
		next++
		if err != nil {
			return false, err
		}
		if !ok || e.files[name].digest != string(files[i]) {
			for _, pending := range trees[:next] {
				out := e.files[pending.name]
				out.digest, out.restoreKey, out.data = "", "", nil
			}
			return false, nil
		}
	}
	return true, e.publishMixed(a, files, trees, "")
}

// Capture in sorted walk order, independent of timestamps, ownership and
// absolute paths. Bazel normalizes generated files to executable outputs.
func (e *executor) captureTree(dir string, t *pendingTree, key string, store cache.Store) error {
	name := t.name
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected directory output %s", dir)
	}
	var members []treeMember
	var total int64
	root := os.DirFS(dir)
	err = fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		// Capture must reject any name the portable decoder can't restore.
		if !fs.ValidPath(name) || !filepath.IsLocal(name) {
			return fmt.Errorf("invalid tree path %q", name)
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
		members = append(members, treeMember{name, size})
		total += int64(len(name)+2*binary.MaxVarintLen64) + size
		return nil
	})
	if err != nil {
		return err
	}
	out := e.files[name]
	tmp, err := newTree(e.outputPath(name))
	if err != nil {
		return err
	}
	t.tmp = tmp
	out.mode = os.ModeDir | 0555
	if e.local && key != "" && total >= cache.StreamThreshold {
		// Local consumers already have the original in the execution tree.
		// Write a private checkout copy and the cache record from the same
		// bytes, without retaining one SDK-sized buffer per concurrent job.
		err = store.PutStream(key, &out.digest, func(dst io.Writer) error {
			record := bufio.NewWriterSize(dst, 128<<10)
			if err := writeTree(dir, tmp, members, record); err != nil {
				return err
			}
			return record.Flush()
		})
		if err == nil {
			t.key = key
			return nil
		}
		// Cache writes are best-effort. If the producer finished, its
		// digest and checkout are complete even if the cache rename failed.
		if out.digest != "" {
			return nil
		}
		// Retry with the buffered path, discarding any partial checkout.
		if err := os.RemoveAll(tmp); err != nil {
			return err
		}
		if err := os.Mkdir(tmp, 0700); err != nil {
			return err
		}
	}
	// Small trees amortize the cache write in one buffer. Isolated
	// consumers also need a portable copy after this action's tree closes.
	record := bytes.NewBuffer(make([]byte, 0, total))
	if err := writeTree(dir, tmp, members, record); err != nil {
		return err
	}
	data := record.Bytes()
	if key != "" {
		store.PutWithDigest(key, data, &out.digest)
	} else if len(out.producer.children) > 0 {
		out.digest = cache.Digest(data)
	}
	if !e.local && len(out.producer.children) > 0 {
		out.data = data
	}
	return nil
}

func writeTree(dir, tmp string, members []treeMember, record io.Writer) error {
	buf := inputBuffers.Get().(*[64 << 10]byte)
	defer inputBuffers.Put(buf)
	var header []byte
	for _, m := range members {
		header = binary.AppendUvarint(header[:0], uint64(len(m.name)))
		header = append(header, m.name...)
		header = binary.AppendUvarint(header, uint64(m.size))
		if _, err := record.Write(header); err != nil {
			return err
		}
		dest := filepath.Join(tmp, m.name)
		if m.size == 0 {
			if err := os.Mkdir(dest, 0755); err != nil {
				return err
			}
			continue
		}
		f, err := os.Open(filepath.Join(dir, m.name))
		if err != nil {
			return err
		}
		output, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0555)
		if err != nil {
			f.Close()
			return err
		}
		// Read one extra byte to detect growth between the walk and copy.
		n, err := io.CopyBuffer(io.MultiWriter(record, output), io.LimitReader(f, m.size), buf[:])
		if closeErr := output.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = f.Chmod(0555)
		}
		f.Close()
		if err != nil {
			return err
		}
		if n != m.size-1 {
			return fmt.Errorf("directory member %s changed during capture", m.name)
		}
	}
	return nil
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
	id := cache.FileIdentity(key, record)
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
		ids = append(ids, cache.FileIdentity(name, info))
		return nil
	})
	if err != nil {
		return ""
	}
	return cache.Key("published-tree", ids)
}

func (e *executor) reuseTree(name, key string) bool {
	stamp := e.treeStamp(e.outputPath(name), key)
	if stamp == "" {
		return false
	}
	digest, ok := (cache.Store{Dir: e.store.Dir}).Get(stamp)
	if !ok || len(digest) != 64 {
		return false
	}
	out := e.files[name]
	out.mode, out.digest, out.restoreKey = os.ModeDir|0555, string(digest), key
	return true
}

func (e *executor) restoreTree(t *pendingTree, key string, store cache.Store) (bool, error) {
	name := t.name
	if e.existing && e.reuseTree(name, key) {
		return true, nil
	}
	out := e.files[name]
	dest := &cache.Output{Digest: &out.digest}
	if e.local {
		dest.Unpack = func(src io.Reader) error {
			t.discard() // retry from the remote after a corrupt local record
			var err error
			t.tmp, err = newTree(e.outputPath(name))
			if err != nil {
				return err
			}
			return unpackTree(t.tmp, src)
		}
	}
	data, ok := store.GetOutput(key, dest)
	if !ok {
		out.digest = ""
		return false, nil
	}
	out.mode = os.ModeDir | 0555
	if data == nil {
		out.restoreKey, t.key = key, key
		return true, nil
	}
	if len(out.producer.children) > 0 {
		out.data = data
	}
	t.discard()
	var err error
	t.tmp, err = newTree(e.outputPath(name))
	if err != nil {
		return false, err
	}
	return true, unpackTree(t.tmp, bytes.NewReader(data))
}

func newTree(dest string) (string, error) {
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, ".fazel-tree-")
}

func (e *executor) commitTree(t *pendingTree) error {
	tmp, name, key := t.tmp, t.name, t.key
	if tmp == "" {
		return nil // reused an existing verified tree
	}
	dest := e.outputPath(name)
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
	return publishTree(tmp, dest)
}

func publishTree(tmp, dest string) error {
	if err := os.Rename(tmp, dest); err != nil {
		if _, statErr := os.Lstat(dest); statErr != nil {
			return err
		}
		return replaceTree(tmp, dest)
	}
	return nil
}

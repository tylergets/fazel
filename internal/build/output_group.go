package build

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"fazel/internal/cache"
)

// Stream the same length-prefixed record as encodeOutputs, hashing each
// file for its consumers while its bytes are already passing through.
func (e *executor) writeOutputs(dst io.Writer, dir string, names []string, sizes []int64) (string, error) {
	var digests strings.Builder
	digests.Grow(64 * len(names))
	var header [binary.MaxVarintLen64]byte
	for i, name := range names {
		file := e.outputPath(name)
		if dir != "" {
			file = filepath.Join(dir, name)
		}
		n := binary.PutUvarint(header[:], uint64(sizes[i]))
		if _, err := dst.Write(header[:n]); err != nil {
			return "", err
		}
		f, err := os.Open(file)
		if err != nil {
			return "", err
		}
		src := io.LimitedReader{R: f, N: sizes[i] + 1}
		digest, err := copyDigest(&src, dst)
		f.Close()
		if err != nil {
			return "", err
		}
		if src.N != 1 {
			return "", fmt.Errorf("%s changed during capture", file)
		}
		digests.WriteString(digest)
	}
	return digests.String(), nil
}

func (e *executor) captureOutputs(store cache.Store, key, dir string, names []string, sizes []int64) (bool, error) {
	var digests string
	err := store.PutStream(key, nil, func(dst io.Writer) error {
		var err error
		digests, err = e.writeOutputs(dst, dir, names, sizes)
		return err
	})
	if err != nil {
		return false, nil // fall back to buffered publication on cache write errors
	}
	for i, name := range names {
		out := e.files[name]
		out.digest = digests[i*64 : (i+1)*64]
		if err := cache.PublishFile(filepath.Join(dir, name), e.outputPath(name), out.mode); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Go compilation produces an archive, export data and an imports list in a
// single record. Reuse the group only if the record and every output have
// the same local identities as on both sides of a verified read.
func (e *executor) outputGroupStamp(key string, names []string, sizes []int64) (string, []string) {
	record, err := e.store.RecordInfo(key)
	if err != nil || !record.Mode().IsRegular() || record.Size() < 64<<10 {
		return "", nil
	}
	ids := make([]string, len(names)+1)
	ids[0] = cache.FileIdentity(key, record)
	if ids[0] == "" {
		return "", nil
	}
	var header [binary.MaxVarintLen64]byte
	size := int64(sha256.Size)
	for i, name := range names {
		dest := e.outputPath(name)
		info, err := os.Lstat(dest)
		if err != nil || info.Mode() != e.files[name].mode {
			return "", nil
		}
		sizes[i] = info.Size()
		size += info.Size() + int64(binary.PutUvarint(header[:], uint64(info.Size())))
		ids[i+1] = cache.FileIdentity(dest, info)
	}
	if size != record.Size() {
		return "", nil
	}
	return cache.Key("published-group", ids), ids[1:]
}

func (e *executor) verifyOutputs(key string, names []string) bool {
	sizes := make([]int64, len(names))
	stamp, ids := e.outputGroupStamp(key, names, sizes)
	if stamp == "" {
		return false
	}
	digests := e.outputMemo.Lookup(e.store.Dir, stamp, len(names))
	if digests == "" {
		if !e.store.Matches(key, func(dst io.Writer) error {
			var err error
			digests, err = e.writeOutputs(dst, "", names, sizes)
			return err
		}) {
			return false
		}
		if after, _ := e.outputGroupStamp(key, names, sizes); after != stamp {
			return false
		}
		e.outputMemo.Remember(stamp, digests)
	}
	for i, name := range names {
		out := e.files[name]
		out.digest = digests[i*64 : (i+1)*64]
		out.restoreKey = ids[i]
	}
	return true
}

// No member may become visible before the last member and the enclosing
// record checksum have been verified. A retry must start with new files.
type pendingOutputs []struct{ tmp, digest string }

func (p *pendingOutputs) discard() {
	for _, file := range *p {
		if file.tmp != "" {
			os.Remove(file.tmp)
		}
	}
	*p = nil
}

func (p *pendingOutputs) unpack(e *executor, names []string, src io.Reader) error {
	p.discard()
	files := make(pendingOutputs, len(names))
	*p = files
	r := bufio.NewReader(src)
	for i, name := range names {
		size, err := binary.ReadUvarint(r)
		if err != nil || size > math.MaxInt64 {
			return fmt.Errorf("invalid size for %s", name)
		}
		dir := filepath.Dir(e.outputPath(name))
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".fazel-output-")
		if err != nil {
			return err
		}
		files[i].tmp = f.Name()
		body := io.LimitedReader{R: r, N: int64(size)}
		files[i].digest, err = copyDigest(&body, f)
		if err == nil {
			err = f.Chmod(e.files[name].mode)
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if body.N != 0 {
			return io.ErrUnexpectedEOF
		}
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return fmt.Errorf("invalid output record suffix")
	}
	return nil
}

func (p pendingOutputs) publish(e *executor, names []string) error {
	for i, name := range names {
		if err := os.Rename(p[i].tmp, e.outputPath(name)); err != nil {
			return err
		}
		p[i].tmp = ""
		e.files[name].digest = p[i].digest
	}
	return nil
}

package build

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"

	"fazel/internal/cache"
)

// Preserve the original tar stream (before stripping, overlays or patches).
// A different encoder can produce different bytes for the same input.
// Keep the pin -> digest observation local and put the actual digest in the
// checked analysis graph. Never ask HTTP to translate a source pin.
func (s *archiveSource) snapshotKey() string {
	kind := "xz-snapshot-v1"
	if s.isGzip() {
		kind = "gzip-snapshot-v1"
	}
	return cache.Key(kind, []string{s.SHA256, s.Integrity, s.CanonicalID})
}

func (s *archiveSource) snapshotDigest(c repositoryCache) string {
	data, ok := cache.Store{Dir: c.store.Dir}.Get(s.snapshotKey())
	if !ok || len(data) != sha256.Size*2 {
		return ""
	}
	return string(data)
}

type tarSnapshot struct {
	cmd   *exec.Cmd
	input io.WriteCloser
	blob  *cache.Blob
	err   error
}

// Compress alongside decoding, not by walking the expanded SDK again.
// Disk, pipe and compressor failures must not invalidate a good extraction.
func startSnapshot(store cache.Store) *tarSnapshot {
	blob, err := store.NewBlob()
	if err != nil {
		return nil
	}
	cmd := exec.Command("zstd", "-1", "--single-thread", "--stdout")
	cmd.Env, cmd.Stdout = []string{}, blob
	input, err := cmd.StdinPipe()
	if err != nil || cmd.Start() != nil {
		if input != nil {
			input.Close()
		}
		blob.Discard()
		return nil
	}
	return &tarSnapshot{cmd: cmd, input: input, blob: blob}
}

func (t *tarSnapshot) Write(p []byte) (int, error) {
	if t.err == nil {
		_, t.err = t.input.Write(p)
	}
	return len(p), nil
}

func (t *tarSnapshot) finish(s *archiveSource, c repositoryCache, verified bool) {
	defer t.blob.Discard()
	t.input.Close()
	err := t.cmd.Wait()
	if !verified || t.err != nil || err != nil {
		return
	}
	if c.progress != nil {
		defer c.progress.Activity("Caching " + s.File)()
	}
	if digest, err := t.blob.Commit("tar-zstd"); err == nil {
		cache.Store{Dir: c.store.Dir}.Put(s.snapshotKey(), []byte(digest))
	}
}

func (s *archiveSource) restoreSnapshot(dest string, c repositoryCache, digest string, prefetch *tarPrefetch) (bool, error) {
	if c.progress != nil {
		defer c.progress.Activity("Restoring " + s.File)()
	}
	// Verify the cache record and the graph's digest before decompression.
	// Use a private path so a concurrent cache replacement cannot change it.
	tmp, err := os.MkdirTemp(c.store.Dir, ".restore-tar-")
	if err != nil {
		return false, nil
	}
	defer os.RemoveAll(tmp)
	var actual string
	out := cache.Output{Path: path.Join(tmp, "archive.zst"), Mode: 0600, Digest: &actual}
	data, ok := c.store.GetOutput(cache.Key("tar-zstd", digest), &out)
	if !ok || actual != digest {
		return false, nil
	}
	var stream io.Reader
	if data != nil {
		stream = bytes.NewReader(data)
	} else {
		f, err := os.Open(out.Path)
		if err != nil {
			return false, nil
		}
		defer f.Close()
		stream = f
	}
	cmd := exec.Command("zstd", "--decompress", "--stdout", "--memory=64MB")
	if s.extractCommand(cmd, stream, dest, nil, prefetch) != nil {
		return false, s.resetExtraction(dest, c, prefetch)
	}
	cache.Store{Dir: c.store.Dir}.Put(s.snapshotKey(), []byte(digest))
	return true, nil
}

// The destination is private and contains only this extraction. No
// overlays, patches or other archives have been applied here yet.
func (s *archiveSource) resetExtraction(dest string, c repositoryCache, prefetch *tarPrefetch) error {
	if prefetch != nil {
		prefetch.finish(c.store.Dir, false)
		*prefetch = tarPrefetch{final: prefetch.final}
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	mode := os.FileMode(0700)
	if s.Output != "" {
		mode = 0755
	}
	return os.Mkdir(dest, mode)
}

// Both encodings use the same confined tar reader. Wait for the decoder's
// checksum and stdin copier before the caller resumes hashing source bytes.
func (s *archiveSource) extractCommand(cmd *exec.Cmd, stream io.Reader, dir string, snapshot *tarSnapshot, prefetch *tarPrefetch) error {
	var stderr bytes.Buffer
	cmd.Env, cmd.Stdin, cmd.Stderr = []string{}, stream, &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var tar io.Reader = out
	if snapshot != nil {
		tar = io.TeeReader(out, snapshot)
	}
	extractErr := s.extractTar(bufio.NewReaderSize(tar, 64<<10), dir, prefetch)
	out.Close()
	err = cmd.Wait()
	if extractErr != nil {
		return extractErr
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", path.Base(cmd.Path), s.File, err, &stderr)
	}
	return nil
}

// SDK archives often start with the runtime, followed by thousands of
// headers and package manager files. Hash one large executable while those
// members are extracted. Renaming the enclosing directory preserves the
// file's identity; an overlay, patch or competing publisher won't match it.
type tarPrefetch struct {
	final, key, digest string
	done               chan struct{}
}

func (p *tarPrefetch) start(root *os.Root, name string) {
	f, err := root.Open(name)
	if err != nil {
		return
	}
	final := path.Join(p.final, name)
	if info, err := f.Stat(); err == nil {
		p.key = cache.FileIdentity(final, info)
	}
	if p.key == "" {
		f.Close()
		return
	}
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		defer f.Close()
		digest, err := copyDigest(f, nil)
		if after, statErr := f.Stat(); err == nil && statErr == nil && cache.FileIdentity(final, after) == p.key {
			p.digest = digest
		}
	}()
}

func (p *tarPrefetch) finish(dir string, verified bool) {
	if p.done != nil {
		<-p.done
		if verified && p.digest != "" {
			cache.Store{Dir: dir}.Put(p.key, []byte(p.digest))
		}
	}
}

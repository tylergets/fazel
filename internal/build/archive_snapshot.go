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
// A different encoder can produce different bytes for the same XZ input.
// Keep the pin -> digest observation local and put the actual digest in the
// checked analysis graph. Never ask HTTP to translate a source pin.
func (s *archiveSource) snapshotKey() string {
	return cache.Key("xz-snapshot-v1", []string{s.SHA256, s.Integrity, s.CanonicalID})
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

// Compress alongside XZ decoding, not by walking the expanded SDK again.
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

func (s *archiveSource) restoreSnapshot(dest string, c repositoryCache, digest string) (bool, error) {
	if c.progress != nil {
		defer c.progress.Activity("Restoring " + s.File)()
	}
	// Verify the cache record and the graph's digest before decompression.
	// Use a private path so a concurrent cache replacement cannot change it.
	tmp, err := os.MkdirTemp(c.store.Dir, ".restore-xz-")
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
	if s.extractCommand(cmd, stream, dest, nil) != nil {
		// No overlays, patches or other archives have been applied yet.
		if err := os.RemoveAll(dest); err != nil {
			return false, err
		}
		mode := os.FileMode(0700)
		if s.Output != "" {
			mode = 0755
		}
		return false, os.Mkdir(dest, mode)
	}
	cache.Store{Dir: c.store.Dir}.Put(s.snapshotKey(), []byte(digest))
	return true, nil
}

// Both encodings use the same confined tar reader. Wait for the decoder's
// checksum and stdin copier before the caller resumes hashing source bytes.
func (s *archiveSource) extractCommand(cmd *exec.Cmd, stream io.Reader, dir string, snapshot *tarSnapshot) error {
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
	extractErr := s.extractTar(bufio.NewReaderSize(tar, 64<<10), dir)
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

package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Output describes one action payload. Large records can stream directly
// to Path or through Unpack. Unpack must use a private destination: it may
// be retried and its result is only verified once GetOutput succeeds.
type Output struct {
	Path   string
	Mode   os.FileMode
	Digest *string
	Unpack func(io.Reader) error
	Memo   *OutputMemo
	// Set only for an existing file verified in place. A downstream miss
	// can clone that file if the same identity still holds.
	Identity string
}

// OutputMemo batches a build's local verification stamps in one record.
// A concurrent build may replace this hint: a missing entry just rehashes
// the artifact. Only keep stamps used in the last build that changed it.
type OutputMemo struct {
	mu          sync.Mutex
	key         string
	known, next map[string]string
}

// Lookup returns one SHA-256 per output, in declaration order. Verification
// stamps describe this worker's checkout only, never a remote cache.
func (m *OutputMemo) Lookup(dir, stamp string, count int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.next == nil {
		m.next = make(map[string]string)
		if cwd, err := os.Getwd(); err == nil {
			m.key = Key("published-files", cwd)
			if data, ok := (Store{Dir: dir}).Get(m.key); ok {
				_ = json.Unmarshal(data, &m.known)
			}
		}
	}
	if digest := m.known[stamp]; len(digest) == count*2*sha256.Size {
		m.next[stamp] = digest
		return digest
	}
	return ""
}

// Remember is called after a lookup miss and verification of all outputs.
func (m *OutputMemo) Remember(stamp, digests string) {
	m.mu.Lock()
	m.next[stamp] = digests
	m.mu.Unlock()
}

// Save is called after all output workers have finished.
func (m *OutputMemo) Save(dir string) {
	if m.key == "" {
		return
	}
	for stamp, digest := range m.next {
		if m.known[stamp] != digest {
			data, _ := json.Marshal(m.next)
			Store{Dir: dir}.Put(m.key, data)
			return
		}
	}
}

func (s Store) local(key string, dest *Output) ([]byte, bool) {
	f, err := os.Open(s.path(key))
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < sha256.Size || !info.Mode().IsRegular() {
		return nil, false
	}
	// Even medium-sized objects benefit from computing the intermediate
	// digest and record checksum together when restoring a local build.
	if dest != nil && dest.Path != "" && info.Size()-sha256.Size >= 64<<10 {
		return nil, dest.restore(f, key, info, Store{Dir: s.Dir})
	}
	if dest != nil && dest.Unpack != nil && info.Size()-sha256.Size >= StreamThreshold {
		var want [sha256.Size]byte
		if _, err := io.ReadFull(f, want[:]); err != nil {
			return nil, false
		}
		h := sha256.New()
		body := io.LimitedReader{R: f, N: info.Size() - sha256.Size}
		if err := dest.Unpack(io.TeeReader(&body, h)); err != nil || body.N != 0 {
			return nil, false
		}
		return nil, bytes.Equal(bindKey(h, key, dest.Digest), want[:])
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil || !valid(key, data, dest) {
		return nil, false
	}
	return data[sha256.Size:], true
}

const transferSize = 128 << 10

var transferBuffers = sync.Pool{New: func() any { return new([transferSize]byte) }}

func copyPayload(dst io.Writer, src *os.File) error {
	buf := transferBuffers.Get().(*[transferSize]byte)
	defer transferBuffers.Put(buf)
	// Hide File.WriteTo so CopyBuffer can reuse the worker's buffer.
	_, err := io.CopyBuffer(dst, struct{ io.Reader }{src}, buf[:])
	return err
}

// Compute the key-bound checksum and, for intermediates only, the content
// digest in a single streaming pass. No output-sized allocations.
func transfer(src *os.File, dst io.Writer, key string, digest *string) ([]byte, error) {
	h := sha256.New()
	if dst == nil {
		dst = h
	} else {
		dst = io.MultiWriter(h, dst)
	}
	if err := copyPayload(dst, src); err != nil {
		return nil, err
	}
	return bindKey(h, key, digest), nil
}

func (out *Output) restore(f *os.File, key string, record os.FileInfo, local Store) bool {
	size := record.Size() - sha256.Size
	var want [sha256.Size]byte
	if _, err := io.ReadFull(f, want[:]); err != nil {
		return false
	}
	// The existing output can supply the payload itself. Check its bytes
	// against the key-bound digest instead of reading two copies into RAM.
	if info, err := os.Lstat(out.Path); err == nil && info.Mode() == out.Mode && info.Size() == size {
		var id, stamp string
		if out.Memo != nil && size >= StreamThreshold {
			id = FileIdentity(out.Path, info)
			if id != "" {
				// Invalidate the memo if either the output or the action
				// record changed. Never read these identities from HTTP.
				stamp = Key("published-file", []string{id, FileIdentity(key, record), hex.EncodeToString(want[:])})
				if digest := out.Memo.Lookup(local.Dir, stamp, 1); digest != "" {
					if out.Digest != nil {
						*out.Digest = digest
					}
					out.Identity = id
					return true
				}
			}
		}
		if previous, err := os.Open(out.Path); err == nil {
			defer previous.Close()
			var digest string
			sum, err := transfer(previous, nil, key, &digest)
			if err == nil && bytes.Equal(sum, want[:]) {
				if out.Digest != nil {
					*out.Digest = digest
				}
				if stamp != "" {
					// Stat the open file, not a concurrent publisher's replacement.
					if after, err := previous.Stat(); err == nil && FileIdentity(out.Path, after) == id {
						out.Memo.Remember(stamp, digest)
						out.Identity = id
					}
				}
				return true
			}
		}
	}
	return writeAtomic(out.Path, out.Mode, func(dst *os.File) error {
		sum, err := transfer(f, dst, key, out.Digest)
		if err != nil || !bytes.Equal(sum, want[:]) {
			return errInvalidRecord
		}
		return nil
	}) == nil
}

// PutFile stores the same record as Put without buffering the source.
func (s Store) PutFile(key, source string, digest *string) error {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	return s.PutStream(key, digest, func(dst io.Writer) error {
		return copyPayload(dst, src)
	})
}

// Matches verifies a published set of files against the local record's
// key-bound checksum without also reading the cached copy of the payload.
func (s Store) Matches(key string, write func(io.Writer) error) bool {
	f, err := os.Open(s.path(key))
	if err != nil {
		return false
	}
	defer f.Close()
	var want [sha256.Size]byte
	if _, err := io.ReadFull(f, want[:]); err != nil {
		return false
	}
	h := sha256.New()
	return write(h) == nil && bytes.Equal(bindKey(h, key, nil), want[:])
}

// PutStream publishes the same record as PutWithDigest while a producer
// serializes the payload. Only commit the checksum after the last byte.
func (s Store) PutStream(key string, digest *string, write func(io.Writer) error) error {
	name := s.path(key)
	err := writeAtomic(name, 0600, func(dst *os.File) error {
		if _, err := dst.Seek(sha256.Size, io.SeekStart); err != nil {
			return err
		}
		h := sha256.New()
		if err := write(io.MultiWriter(h, dst)); err != nil {
			return err
		}
		_, err := dst.WriteAt(bindKey(h, key, digest), 0)
		return err
	})
	if err != nil {
		return err
	}
	return s.uploadRecord(key)
}

// Blob is a streaming record whose key is only known after encoding. Keep
// its checksum state so publishing doesn't require rereading the payload.
type Blob struct {
	io.Writer
	file  *os.File
	sum   hash.Hash
	store Store
}

func (s Store) NewBlob() (*Blob, error) {
	f, err := os.CreateTemp(s.Dir, ".blob-")
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(sha256.Size, io.SeekStart); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	h := sha256.New()
	return &Blob{io.MultiWriter(h, f), f, h, s}, nil
}

// Discard any unpublished bytes, including after a failed Commit.
func (b *Blob) Discard() {
	if b.file != nil {
		b.file.Close()
		os.Remove(b.file.Name())
	}
}

func (b *Blob) Commit(kind string) (string, error) {
	digest := hex.EncodeToString(b.sum.Sum(nil))
	key := Key(kind, digest)
	if _, err := b.file.WriteAt(bindKey(b.sum, key, nil), 0); err != nil {
		return "", err
	}
	if err := b.file.Close(); err != nil {
		return "", err
	}
	name := b.store.path(key)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return "", err
	}
	if err := os.Rename(b.file.Name(), name); err != nil {
		return "", err
	}
	b.file = nil
	return digest, b.store.uploadRecord(key)
}

func (s Store) uploadRecord(key string) error {
	if !s.Upload || s.Remote == "" {
		return nil
	}
	entry, err := os.Open(s.path(key))
	if err != nil {
		return err
	}
	defer entry.Close()
	info, err := entry.Stat()
	if err != nil {
		return err
	}
	s.upload(key, entry, info.Size())
	return nil
}

// PublishFile links a fresh output on the same filesystem, or copies to
// a temporary file before replacing an existing or cross-device output.
func PublishFile(source, dest string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	if err := os.Link(source, dest); err == nil {
		return nil
	} else if os.IsExist(err) {
		// A configuration mirror may already point at the verified source.
		if dst, err := os.Lstat(dest); err == nil && dst.Mode() == mode {
			if src, err := os.Lstat(source); err == nil && os.SameFile(src, dst) {
				return nil
			}
		}
	}
	return writeAtomic(dest, mode, func(dst *os.File) error {
		src, err := os.Open(source)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(dst, src)
		return err
	})
}

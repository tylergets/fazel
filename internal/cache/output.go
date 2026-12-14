package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
)

// Output describes one raw (unframed) action output. When needed, Digest
// receives the content hash used by downstream actions.
type Output struct {
	Path   string
	Mode   os.FileMode
	Digest *string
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
	if dest != nil && info.Size()-sha256.Size >= StreamThreshold {
		return nil, dest.restore(f, key, info.Size()-sha256.Size)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil || !valid(key, data) {
		return nil, false
	}
	return data[sha256.Size:], true
}

// Compute the key-bound checksum and, for intermediates only, the content
// digest in a single streaming pass. No output-sized allocations.
func transfer(src *os.File, dst io.Writer, key string, digest *string) ([]byte, error) {
	h := sha256.New()
	io.WriteString(h, key)
	writers := []io.Writer{h}
	if dst != nil {
		writers = append(writers, dst)
	}
	content := sha256.New()
	if digest != nil {
		writers = append(writers, content)
	}
	if _, err := io.Copy(io.MultiWriter(writers...), src); err != nil {
		return nil, err
	}
	if digest != nil {
		*digest = hex.EncodeToString(content.Sum(nil))
	}
	return h.Sum(nil), nil
}

func (out Output) restore(f *os.File, key string, size int64) bool {
	var want [sha256.Size]byte
	if _, err := io.ReadFull(f, want[:]); err != nil {
		return false
	}
	// The existing output can supply the payload itself. Check its bytes
	// against the key-bound digest instead of reading two copies into RAM.
	if info, err := os.Lstat(out.Path); err == nil && info.Mode() == out.Mode && info.Size() == size {
		if previous, err := os.Open(out.Path); err == nil {
			sum, err := transfer(previous, nil, key, out.Digest)
			previous.Close()
			if err == nil && bytes.Equal(sum, want[:]) {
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
	name := s.path(key)
	err = writeAtomic(name, 0600, func(dst *os.File) error {
		if _, err := dst.Seek(sha256.Size, io.SeekStart); err != nil {
			return err
		}
		sum, err := transfer(src, dst, key, digest)
		if err != nil {
			return err
		}
		_, err = dst.WriteAt(sum, 0)
		return err
	})
	if err != nil || !s.Upload || s.Remote == "" {
		return err
	}
	entry, err := os.Open(name)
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
	if os.Link(source, dest) == nil {
		return nil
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

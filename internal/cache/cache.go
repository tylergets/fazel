// Package cache stores analysis graphs and action outputs across build processes.
package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Bump when analysis semantics, the execution environment or the wire format changes.
const version = "v3"

type Store struct {
	Dir, Remote string
	Upload      bool
}

func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func Key(kind string, value any) string {
	data, err := json.Marshal([]any{version, kind, value})
	if err != nil {
		panic(err) // Cache keys consist only of JSON data.
	}
	return Digest(data)
}

func (s Store) path(key string) string {
	return filepath.Join(s.Dir, version, key[:2], key[2:])
}

// RecordInfo identifies the local copy only. Replacing an action record
// must also invalidate any local shortcuts for its materialized output.
func (s Store) RecordInfo(key string) (os.FileInfo, error) {
	return os.Lstat(s.path(key))
}

func (s Store) url(key string) string {
	return strings.TrimRight(s.Remote, "/") + "/" + version + "/" + key
}

// Append the fixed-width key last. Streaming intermediates can snapshot
// the content digest before binding the same hash state to the cache key.
func bindKey(h hash.Hash, key string, digest *string) []byte {
	if digest != nil {
		*digest = hex.EncodeToString(h.Sum(nil))
	}
	io.WriteString(h, key)
	return h.Sum(nil)
}

func checksum(key string, data []byte, digest *string) []byte {
	h := sha256.New()
	h.Write(data)
	return bindKey(h, key, digest)
}

func valid(key string, entry []byte, dest *Output) bool {
	if len(entry) < sha256.Size {
		return false
	}
	var digest *string
	if dest != nil {
		digest = dest.Digest
	}
	return bytes.Equal(entry[:sha256.Size], checksum(key, entry[sha256.Size:], digest))
}

// A transfer can take longer than the connection deadline for a large
// library. Keep the original short wait for an unresponsive cache.
var client = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = 5 * time.Second
	return &http.Client{Timeout: 5 * time.Minute, Transport: transport}
}()

const (
	StreamThreshold = 1 << 20
	maxRecordSize   = 4 << 30
	// Bound allocations based on an unverified HTTP Content-Length.
	maxBufferedRecord = 64 << 20
)

func (s Store) Get(key string) ([]byte, bool) {
	return s.GetOutput(key, nil)
}

// GetOutput returns the payload like Get, except a large single output is
// streamed directly to dest. In that case the result is (nil, true).
func (s Store) GetOutput(key string, dest *Output) ([]byte, bool) {
	if data, ok := s.local(key, dest); ok {
		return data, true
	}
	if s.Remote == "" {
		return nil, false
	}
	resp, err := client.Get(s.url(key))
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	if resp.ContentLength > maxRecordSize {
		return nil, false
	}
	// Graphs and other in-memory consumers need the complete payload anyway.
	// For bounded, known lengths, return the bytes we verify below instead
	// of reopening and hashing a newly written disk record a second time.
	limit := int64(maxBufferedRecord)
	if dest != nil && (dest.Path != "" || dest.Unpack != nil) {
		limit = StreamThreshold
	}
	if resp.ContentLength > limit || resp.ContentLength < 0 {
		// Stream to a private output while filling the local cache. Neither
		// the file nor an unpacked tree is published on a bad checksum.
		if dest != nil && dest.Path != "" {
			err := writeAtomic(dest.Path, dest.Mode, func(out *os.File) error {
				return s.receive(key, resp.Body, out, dest)
			})
			return nil, err == nil
		}
		if err := s.receive(key, resp.Body, nil, dest); err != nil {
			return nil, false
		}
		if dest != nil && dest.Unpack != nil {
			return nil, true
		}
		return s.local(key, dest)
	}
	data := make([]byte, resp.ContentLength)
	_, err = io.ReadFull(resp.Body, data)
	if err != nil || !valid(key, data, dest) {
		return nil, false
	}
	_ = WriteFile(s.path(key), data, 0600)
	return data[sha256.Size:], true
}

func (s Store) Put(key string, data []byte) {
	s.PutWithDigest(key, data, nil)
}

// PutWithDigest also returns the payload's digest before binding the record
// to its action key, avoiding a second pass over large intermediates.
func (s Store) PutWithDigest(key string, data []byte, digest *string) {
	sum := checksum(key, data, digest)
	if err := writeAtomic(s.path(key), 0600, func(f *os.File) error {
		if len(data) < 4096 {
			_, err := f.Write(append(sum, data...))
			return err
		}
		if _, err := f.Write(sum); err != nil {
			return err
		}
		_, err := f.Write(data)
		return err
	}); err != nil {
		fmt.Fprintf(os.Stderr, "cache write: %v\n", err)
	}
	if s.Remote == "" || !s.Upload {
		return
	}
	s.upload(key, io.MultiReader(bytes.NewReader(sum), bytes.NewReader(data)), int64(len(sum)+len(data)))
}

func (s Store) upload(key string, reader io.Reader, size int64) {
	req, err := http.NewRequest(http.MethodPut, s.url(key), reader)
	if err != nil {
		return
	}
	req.ContentLength = size
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cache upload: %v\n", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(os.Stderr, "cache upload: %s\n", resp.Status)
	}
}

// WriteFile publishes only complete files, even when multiple worktrees race.
func WriteFile(name string, data []byte, mode os.FileMode) error {
	return writeAtomic(name, mode, func(f *os.File) error {
		_, err := f.Write(data)
		return err
	})
}

func writeAtomic(name string, mode os.FileMode, write func(*os.File) error) error {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".fazel-*")
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Chmod(mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), name)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

var errInvalidRecord = errors.New("invalid cache record")

// Never publish a partial upload. Verify the key-bound checksum as the
// payload arrives, without retaining an artifact-sized buffer per request.
func (s Store) receive(key string, body io.Reader, out *os.File, dest *Output) error {
	var sum [sha256.Size]byte
	if _, err := io.ReadFull(body, sum[:]); err != nil {
		return errInvalidRecord
	}
	return writeAtomic(s.path(key), 0600, func(f *os.File) error {
		if _, err := f.Write(sum[:]); err != nil {
			return err
		}
		h := sha256.New()
		dst := io.MultiWriter(f, h)
		if out != nil {
			dst = io.MultiWriter(dst, out)
		}
		var digest *string
		if dest != nil {
			digest = dest.Digest
		}
		src := &io.LimitedReader{R: body, N: maxRecordSize - sha256.Size + 1}
		if dest != nil && dest.Unpack != nil {
			if err := dest.Unpack(io.TeeReader(src, dst)); err != nil {
				return errInvalidRecord
			}
			// Reject an unpacker that stopped at a valid prefix.
			var extra [1]byte
			if _, err := io.ReadFull(src, extra[:]); err != io.EOF {
				return errInvalidRecord
			}
		} else {
			buf := transferBuffers.Get().(*[transferSize]byte)
			defer transferBuffers.Put(buf)
			if _, err := io.CopyBuffer(dst, src, buf[:]); err != nil {
				return err
			}
		}
		if src.N == 0 || !bytes.Equal(sum[:], bindKey(h, key, digest)) {
			return errInvalidRecord
		}
		return nil
	})
}

// Handler serves a cache directory. Workers sharing a directory need no
// in-memory index or session affinity. Only expose it to trusted builders.
func (s Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/"+version+"/{key}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		if decoded, err := hex.DecodeString(key); err != nil || len(decoded) != sha256.Size {
			http.Error(w, "invalid cache key", http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet:
			http.ServeFile(w, r, s.path(key))
		case http.MethodPut:
			if r.ContentLength > maxRecordSize {
				http.Error(w, "cache record too large", http.StatusRequestEntityTooLarge)
				return
			}
			var err error
			if r.ContentLength >= 0 && r.ContentLength < 4096 {
				data := make([]byte, r.ContentLength)
				if _, err = io.ReadFull(r.Body, data); err != nil || !valid(key, data, nil) {
					err = errInvalidRecord
				} else {
					err = WriteFile(s.path(key), data, 0600)
				}
			} else {
				err = s.receive(key, r.Body, nil, nil)
			}
			if errors.Is(err, errInvalidRecord) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			} else if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	return mux
}

// Package cache stores analysis graphs and action outputs across build processes.
package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Bump when analysis semantics, the execution environment or the wire format changes.
const version = "v2"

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

func (s Store) url(key string) string {
	return strings.TrimRight(s.Remote, "/") + "/" + version + "/" + key
}

// Bind the checksum to the lookup key so a misplaced record is a miss too.
func checksum(key string, data []byte) []byte {
	h := sha256.New()
	io.WriteString(h, key)
	h.Write(data)
	return h.Sum(nil)
}

func valid(key string, entry []byte) bool {
	return len(entry) >= sha256.Size && bytes.Equal(entry[:sha256.Size], checksum(key, entry[sha256.Size:]))
}

var client = &http.Client{Timeout: 5 * time.Second}

func (s Store) Get(key string) ([]byte, bool) {
	if data, err := os.ReadFile(s.path(key)); err == nil && valid(key, data) {
		return data[sha256.Size:], true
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
	data, err := io.ReadAll(resp.Body)
	if err != nil || !valid(key, data) {
		return nil, false
	}
	_ = WriteFile(s.path(key), data, 0600)
	return data[sha256.Size:], true
}

func (s Store) Put(key string, data []byte) {
	entry := append(checksum(key, data), data...)
	if err := WriteFile(s.path(key), entry, 0600); err != nil {
		fmt.Fprintf(os.Stderr, "cache write: %v\n", err)
	}
	if s.Remote == "" || !s.Upload {
		return
	}
	req, err := http.NewRequest(http.MethodPut, s.url(key), bytes.NewReader(entry))
	if err != nil {
		return
	}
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
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".fazel-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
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
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
			if err != nil || !valid(key, data) {
				http.Error(w, "invalid cache record", http.StatusBadRequest)
				return
			}
			if err := WriteFile(s.path(key), data, 0600); err != nil {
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

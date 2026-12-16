package build

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	_ "crypto/sha512" // register SHA-384 and SHA-512 for crypto.Hash.New
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

type downloadedFile struct {
	File, SHA256   string
	NPM, Integrity string   `json:",omitempty"`
	Release        string   `json:",omitempty"`
	Mirrors        []string `json:",omitempty"`
}

func offlineAuth(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ctx, value starlark.Value
	params := []any{"ctx", &ctx}
	switch fn.Name() {
	case "read_netrc":
		params = append(params, "filename", &value)
	case "get_auth":
		params = append(params, "urls", &value)
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	return starlark.NewDict(0), nil
}

func parseIntegrity(s string) (crypto.Hash, []byte, error) {
	name, encoded, _ := strings.Cut(s, "-")
	var algorithm crypto.Hash
	switch name {
	case "sha256":
		algorithm = crypto.SHA256
	case "sha384":
		algorithm = crypto.SHA384
	case "sha512":
		algorithm = crypto.SHA512
	default:
		return 0, nil, fmt.Errorf("unsupported integrity algorithm %q", name)
	}
	sum, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(sum) != algorithm.Size() || strings.ContainsAny(encoded, "\r\n") {
		return 0, nil, fmt.Errorf("invalid %s integrity %q", algorithm, s)
	}
	return algorithm, sum, nil
}

func downloadResult(digest, integrity string) starlark.Value {
	fields := starlark.StringDict{"success": starlark.True}
	if integrity == "" || strings.HasPrefix(integrity, "sha256-") {
		sum, _ := hex.DecodeString(digest)
		integrity = "sha256-" + base64.StdEncoding.EncodeToString(sum)
		fields["sha256"] = starlark.String(digest)
	}
	fields["integrity"] = starlark.String(integrity)
	return record("download_result", fields)
}

func downloadURLs(v starlark.Value) ([]string, error) {
	if raw, ok := starlark.AsString(v); ok {
		return []string{raw}, nil
	}
	var urls stringList
	if err := urls.Unpack(v); err != nil || len(urls) == 0 {
		return nil, fmt.Errorf("expected a URL or a nonempty list of URLs")
	}
	return urls, nil
}

// Bazel uses the first URL's basename for the distdir and archive format.
// Promote the first supported URL to the primary origin. A private mirror
// followed by a GitHub release then shares the direct release's cache keys.
func publicOrigins(file string, urls []string) (npm, release string, mirrors []string) {
	for _, raw := range urls {
		if path.Base(raw) != file || raw == npm || raw == release {
			continue
		}
		if npm == "" && release == "" {
			npm, release = npmURL(raw), releaseURL(raw)
		} else if (releaseURL(raw) != "" || npmURL(raw) != "") && !slices.Contains(mirrors, raw) {
			mirrors = append(mirrors, raw)
		}
	}
	return npm, release, mirrors
}

// rules_nodejs passes {url: {}} even when no credentials are configured.
func publicDownload(auth, headers *starlark.Dict) bool {
	if headers != nil && headers.Len() != 0 {
		return false
	}
	if auth != nil {
		for _, pair := range auth.Items() {
			if entry, ok := pair[1].(*starlark.Dict); !ok || entry.Len() != 0 {
				return false
			}
		}
	}
	return true
}

// Resolve only pinned files. npm uses SHA-512 SRI;
// also record a SHA-256 digest for local reconstruction and action keys.
func (w *repoWork) pinnedDownload(urls []string, output, digest, integrity string, executable, public, block bool) (func() (starlark.Value, error), error) {
	raw := urls[0]
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid download URL for %s", output)
	}
	filename := path.Base(u.Path)
	if (digest == "") == (integrity == "") {
		return nil, fmt.Errorf("download %s requires exactly one of sha256 and integrity", filename)
	}
	algorithm := crypto.SHA256
	var want []byte
	if integrity != "" {
		algorithm, want, err = parseIntegrity(integrity)
		if err != nil {
			return nil, err
		}
	}
	pin := &downloadedFile{File: filename, SHA256: digest}
	if public {
		pin.NPM, pin.Release, pin.Mirrors = publicOrigins(filename, urls)
	} else {
		pin.NPM = npmURL(raw)
	}
	if pin.NPM != "" || pin.Release != "" {
		pin.Integrity = integrity
	}
	// After the first apt resolution the extension supplies an integrity
	// from lockfile facts. Reuse the URL-scoped index offline only if its
	// bytes match that pin, otherwise try the normal pinned sources.
	if w.module && !executable && algorithm == crypto.SHA256 && ubuntuIndex.MatchString(pin.Release) {
		expected := digest
		if integrity != "" {
			expected = hex.EncodeToString(want)
		}
		if data, err := w.a.localMetadata(pin.Release); err == nil && strings.EqualFold(cache.Digest(data), expected) {
			return func() (starlark.Value, error) {
				_, err := w.writeData(output, data, false)
				return downloadResult(expected, integrity), err
			}, nil
		}
	}
	fetch := startDownload(w, block, func() (string, error) { return w.a.downloadPath(pin) })
	return func() (starlark.Value, error) {
		source, err := fetch()
		if err != nil {
			return nil, err
		}
		// A tool repository often just adds a BUILD file to a pinned
		// binary. Verify the pin here, but don't copy the binary into a
		// scratch tree only to hash it again and delete it at finish.
		if digest != "" && w.root == nil && w.archive == nil && !w.module {
			sum, err := streamDigest(source, nil)
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(sum, digest) {
				return nil, fmt.Errorf("download checksum mismatch for %s", pin.File)
			}
			file := repoFile{Download: pin}
			if executable {
				file.Exec = 0111
			}
			if err := w.bufferFile(output, file); err != nil {
				return nil, err
			}
			return w.recordDownload(output, pin, sum, integrity), nil
		}
		return w.copyDownload(source, output, pin, integrity, algorithm, want, executable)
	}, nil
}

func (w *repoWork) copyDownload(source, output string, pin *downloadedFile, integrity string, algorithm crypto.Hash, want []byte, executable bool) (starlark.Value, error) {
	src, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if err := w.open(); err != nil {
		return nil, err
	}
	if err := w.root.MkdirAll(path.Dir(output), 0755); err != nil {
		return nil, err
	}
	mode := os.FileMode(0644)
	if executable {
		mode = 0755
	}
	dest, err := w.root.OpenFile(output, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	sri := h
	writers := []io.Writer{dest, h}
	if algorithm != crypto.SHA256 {
		sri = algorithm.New()
		writers = append(writers, sri)
	}
	_, err = io.Copy(io.MultiWriter(writers...), src)
	closeErr := dest.Close()
	if err != nil {
		w.root.Remove(output)
		return nil, err
	}
	if closeErr != nil {
		w.root.Remove(output)
		return nil, closeErr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if pin.SHA256 != "" && !strings.EqualFold(pin.SHA256, sum) || integrity != "" && !bytes.Equal(want, sri.Sum(nil)) {
		w.root.Remove(output)
		return nil, fmt.Errorf("download checksum mismatch for %s", pin.File)
	}
	return w.recordDownload(output, pin, sum, integrity), nil
}

func (w *repoWork) recordDownload(output string, pin *downloadedFile, sum, integrity string) starlark.Value {
	if w.downloads == nil {
		w.downloads = map[string]*downloadedFile{}
	}
	pin.SHA256 = sum
	w.downloads[output] = pin
	return downloadResult(sum, integrity)
}

func (w *repoWork) delete(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "path", &value); err != nil {
		return nil, err
	}
	name, err := w.relativePath(value)
	if err != nil {
		return nil, err
	}
	if w.archive != nil {
		// Bazel's patch helper deletes its scratch directory even when
		// no patches were supplied. Never modify a published snapshot.
		exists, err := w.inspectArchive(name, "lstat")
		if err != nil {
			return nil, err
		}
		if len(exists) == 0 {
			return starlark.False, nil
		}
		for file := range w.archive.Files {
			if file == name || strings.HasPrefix(file, name+"/") {
				delete(w.archive.Files, file)
			}
		}
		w.archive.Deleted = append(w.archive.Deleted, name)
		if w.walk != nil {
			return starlark.True, w.walk.RemoveAll(name)
		}
		return starlark.True, nil
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	if _, err := w.root.Lstat(name); os.IsNotExist(err) {
		return starlark.False, nil
	} else if err != nil {
		return nil, err
	}
	return starlark.True, w.root.RemoveAll(name)
}

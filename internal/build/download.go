package build

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"strings"

	"go.starlark.net/starlark"
)

type downloadedFile struct {
	File, SHA256 string
}

func firstURL(v starlark.Value) (string, error) {
	if raw, ok := starlark.AsString(v); ok {
		return raw, nil
	}
	var urls stringList
	if err := urls.Unpack(v); err != nil || len(urls) == 0 {
		return "", fmt.Errorf("expected a URL or a nonempty list of URLs")
	}
	return urls[0], nil
}

// Resolve only pinned files in the offline distdir. npm uses SHA-512 SRI;
// also record a SHA-256 digest for local reconstruction and action keys.
func (w *repoWork) download(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var urls, target starlark.Value
	var digest, integrity, canonical string
	var executable bool
	var auth *starlark.Dict
	if len(args) > 4 {
		return nil, fmt.Errorf("download supports at most four positional arguments")
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "url", &urls, "output", &target,
		"sha256?", &digest, "executable?", &executable, "auth?", &auth, "canonical_id?", &canonical, "integrity?", &integrity); err != nil {
		return nil, err
	}
	raw, err := firstURL(urls)
	if err != nil {
		return nil, err
	}
	output, err := w.relativePath(target)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid download URL for %s", output)
	}
	filename := path.Base(u.Path)
	source, err := distPath(filename)
	if err != nil {
		return nil, err
	}
	if (digest == "") == (integrity == "") {
		return nil, fmt.Errorf("download %s requires exactly one of sha256 and integrity", filename)
	}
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
	sri, prefix := h, "sha256-"
	writers := []io.Writer{dest, h}
	switch {
	case strings.HasPrefix(integrity, "sha384-"):
		sri, prefix = sha512.New384(), "sha384-"
	case strings.HasPrefix(integrity, "sha512-"):
		sri, prefix = sha512.New(), "sha512-"
	}
	if sri != h {
		writers = append(writers, sri)
	}
	_, err = io.Copy(io.MultiWriter(writers...), src)
	closeErr := dest.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	actual := prefix + base64.StdEncoding.EncodeToString(sri.Sum(nil))
	if digest != "" && !strings.EqualFold(digest, sum) || integrity != "" && integrity != actual {
		return nil, fmt.Errorf("download checksum mismatch for %s", filename)
	}
	if w.downloads == nil {
		w.downloads = map[string]*downloadedFile{}
	}
	w.downloads[output] = &downloadedFile{filename, sum}
	return record("download_result", starlark.StringDict{
		"success": starlark.True, "sha256": starlark.String(sum), "integrity": starlark.String(actual),
	}), nil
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

package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

type archiveSource struct {
	File, SHA256, Prefix string
	PatchStrip           int
	Patches              [][]byte `json:",omitempty"`
}

func integritySHA256(s string) (string, error) {
	encoded, ok := strings.CutPrefix(s, "sha256-")
	sum, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || len(sum) != sha256.Size {
		return "", fmt.Errorf("expected sha256 integrity, got %q", s)
	}
	return hex.EncodeToString(sum), nil
}

func archiveFromURL(raw, digest, prefix string) (*archiveSource, error) {
	u, err := url.Parse(raw)
	if err != nil || !validPath(path.Base(u.Path)) || prefix != "" && !fs.ValidPath(prefix) {
		return nil, fmt.Errorf("invalid archive URL or strip_prefix: %q, %q", raw, prefix)
	}
	if data, err := hex.DecodeString(digest); err != nil || len(data) != sha256.Size {
		return nil, fmt.Errorf("archive %s requires SHA-256", raw)
	}
	return &archiveSource{File: path.Base(u.Path), SHA256: strings.ToLower(digest), Prefix: prefix}, nil
}

func (r *resolver) httpArchive(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name, raw, digest, integrity, prefix string
	var urls stringList
	if err := starlark.UnpackArgs("http_archive", args, kwargs, "name", &name, "url?", &raw, "urls?", &urls, "sha256?", &digest, "integrity?", &integrity, "strip_prefix?", &prefix); err != nil {
		return nil, err
	}
	if !validRepo(name) {
		return nil, fmt.Errorf("invalid repository @%s", name)
	}
	if _, exists := r.imports[""][name]; exists {
		return nil, fmt.Errorf("duplicate repository @%s", name)
	}
	if raw == "" && len(urls) > 0 {
		raw = urls[0]
	}
	if integrity != "" {
		if digest != "" {
			return nil, fmt.Errorf("specify only one of sha256 and integrity")
		}
		var err error
		digest, err = integritySHA256(integrity)
		if err != nil {
			return nil, err
		}
	}
	source, err := archiveFromURL(raw, digest, prefix)
	if err != nil {
		return nil, err
	}
	if r.archives == nil {
		r.archives = map[string]*archiveSource{}
	}
	r.archives[name] = source
	r.imports[""][name] = repoImport{name: name}
	return starlark.None, nil
}

func (r *resolver) moduleSource(name, version string) (*archiveSource, error) {
	dir := path.Join(name, version)
	data, err := r.metadata(dir + "/source.json")
	if err != nil {
		return nil, err
	}
	var src struct {
		URL, Integrity, Type string
		StripPrefix          string `json:"strip_prefix"`
		PatchStrip           int    `json:"patch_strip"`
		Patches              json.RawMessage
		Overlay              map[string]string
	}
	if err := json.Unmarshal(data, &src); err != nil {
		return nil, err
	}
	if src.Type != "" && src.Type != "archive" || len(src.Overlay) != 0 {
		return nil, fmt.Errorf("%s: unsupported registry source or overlay", dir)
	}
	digest, err := integritySHA256(src.Integrity)
	if err != nil {
		return nil, err
	}
	source, err := archiveFromURL(src.URL, digest, src.StripPrefix)
	if err != nil || len(src.Patches) == 0 {
		return source, err
	}
	source.PatchStrip = src.PatchStrip
	// Patches are applied in declaration order, not sorted by filename.
	d := json.NewDecoder(bytes.NewReader(src.Patches))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("%s: invalid patches", dir)
	}
	for d.More() {
		key, err := d.Token()
		filename, ok := key.(string)
		if err != nil || !ok || !fs.ValidPath(filename) {
			return nil, fmt.Errorf("%s: invalid patch filename", dir)
		}
		var integrity string
		if err := d.Decode(&integrity); err != nil {
			return nil, err
		}
		want, err := integritySHA256(integrity)
		if err != nil {
			return nil, err
		}
		patch, err := r.metadata(path.Join(dir, "patches", filename))
		if err != nil {
			return nil, err
		}
		if cache.Digest(patch) != want {
			return nil, fmt.Errorf("%s: SHA-256 mismatch for patch %s", dir, filename)
		}
		source.Patches = append(source.Patches, patch)
	}
	return source, nil
}

// Only publish a complete, verified repository. Concurrent requests may
// extract independently, but the first rename wins and future hits need
// neither the distdir nor another decompression pass.
func (r *repository) materializeArchive(cacheDir string) error {
	src := r.Archive
	base := path.Join(cacheDir, "repositories")
	r.archiveRoot = path.Join(base, cache.Key("archive-v1", src))
	if info, err := os.Stat(r.archiveRoot); err == nil && info.IsDir() {
		return nil
	}
	dist := os.Getenv("BAZEL_DISTDIR")
	if dist == "" || !validPath(src.File) || path.Base(src.File) != src.File {
		return fmt.Errorf("expected %q in BAZEL_DISTDIR", src.File)
	}
	f, err := os.Open(path.Join(dist, src.File))
	if err != nil {
		return err
	}
	defer f.Close()
	if err := os.MkdirAll(base, 0755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(base, ".extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	sum := sha256.New()
	stream := io.TeeReader(f, sum)
	extractErr := src.extract(stream, temp)
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != src.SHA256 {
		return fmt.Errorf("SHA-256 mismatch for %s", src.File)
	}
	if extractErr != nil {
		return extractErr
	}
	for _, patch := range src.Patches {
		cmd := exec.Command("patch", "--batch", "--forward", "--fuzz=0", fmt.Sprintf("-p%d", src.PatchStrip))
		cmd.Dir = temp
		cmd.Stdin = bytes.NewReader(patch)
		if log, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("patch %s: %w: %s", src.File, err, log)
		}
	}
	if err := os.Rename(temp, r.archiveRoot); err != nil {
		if info, statErr := os.Stat(r.archiveRoot); statErr != nil || !info.IsDir() {
			return err
		}
	}
	return nil
}

func (s *archiveSource) extract(stream io.Reader, dir string) error {
	switch {
	case strings.HasSuffix(s.File, ".tar.gz"), strings.HasSuffix(s.File, ".tgz"):
		gz, err := gzip.NewReader(stream)
		if err != nil {
			return err
		}
		defer gz.Close()
		stream = gz
	case strings.HasSuffix(s.File, ".tar"):
	default:
		return fmt.Errorf("unsupported archive type: %s", s.File)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(stream)
	// Release archives typically group many small files by directory. Reuse
	// one directory handle and one copy buffer without trusting member paths.
	parent := root
	parentName := "."
	defer func() {
		if parent != root {
			parent.Close()
		}
	}()
	buf := make([]byte, 64<<10)
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if name == "" && h.Name == "./" {
			continue
		}
		if !fs.ValidPath(name) {
			return fmt.Errorf("invalid archive member %q", h.Name)
		}
		if s.Prefix != "" {
			var ok bool
			name, ok = strings.CutPrefix(name, s.Prefix+"/")
			if !ok {
				continue
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if dir := path.Dir(name); dir != parentName {
				if parent != root {
					parent.Close()
				}
				parent, parentName = root, dir
				if dir != "." {
					if err := root.MkdirAll(dir, 0755); err != nil {
						return err
					}
					sub, err := root.OpenRoot(dir)
					if err != nil {
						return err
					}
					parent = sub
				}
			}
			f, err := parent.OpenFile(path.Base(name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644|os.FileMode(h.Mode&0111))
			if err != nil {
				return err
			}
			// Hide File.ReadFrom so CopyBuffer uses the shared buffer.
			_, copyErr := io.CopyBuffer(struct{ io.Writer }{f}, tr, buf)
			err = f.Close()
			if copyErr != nil {
				return copyErr
			}
			if err != nil {
				return err
			}
			files++
		default:
			return fmt.Errorf("unsupported archive member %q (type %c)", name, h.Typeflag)
		}
	}
	if files == 0 {
		return fmt.Errorf("%s: no files for strip_prefix %q", s.File, s.Prefix)
	}
	_, err = io.Copy(io.Discard, stream)
	return err
}

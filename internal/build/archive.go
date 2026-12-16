package build

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

type archiveSource struct {
	File, SHA256, Prefix string
	Integrity            string   `json:",omitempty"`
	NPM                  string   `json:",omitempty"`
	Release              string   `json:",omitempty"`
	Mirrors              []string `json:",omitempty"`
	RegistrySource       string   `json:",omitempty"`
	CanonicalID          string   `json:",omitempty"`
	Format               string   `json:",omitempty"`
	PatchStrip           int
	Patches              [][]byte            `json:",omitempty"`
	Overlay              map[string][]byte   `json:",omitempty"`
	Output               string              `json:",omitempty"`
	Additional           []*archiveSource    `json:",omitempty"`
	Deleted              []string            `json:",omitempty"`
	Files                map[string]repoFile `json:",omitempty"`
	Override             *overridePatches    `json:",omitempty"`
}

// Registry and root patch files are tracked by digest. Patch commands can
// observe host state, so keep those repositories in graph validation.
func (src *archiveSource) pinned() bool {
	return src != nil && (src.Override == nil || len(src.Override.Commands) == 0)
}

func pinnedArchive(raw, digest, integrity, prefix, format string) (*archiveSource, error) {
	u, err := url.Parse(raw)
	// A trailing directory separator is optional (e.g. rules_swift's
	// swift-protobuf archive). Validate the directory before matching members.
	if err != nil || !validPath(path.Base(u.Path)) || prefix != "" && !fs.ValidPath(strings.TrimSuffix(prefix, "/")) {
		return nil, fmt.Errorf("invalid archive URL or strip_prefix: %q, %q", raw, prefix)
	}
	source := &archiveSource{File: path.Base(u.Path), Prefix: strings.TrimSuffix(prefix, "/"), NPM: npmURL(raw)}
	if integrity != "" {
		if digest != "" {
			return nil, fmt.Errorf("specify only one of sha256 and integrity")
		}
		algorithm, want, err := parseIntegrity(integrity)
		if err != nil {
			return nil, err
		}
		// Preserve the same archive key for hex and SRI SHA-256 pins.
		if algorithm == crypto.SHA256 {
			source.SHA256 = hex.EncodeToString(want)
		} else {
			source.Integrity = integrity
		}
	} else if data, err := hex.DecodeString(digest); err != nil || len(data) != sha256.Size {
		return nil, fmt.Errorf("archive %s requires sha256 or integrity", raw)
	} else {
		source.SHA256 = strings.ToLower(digest)
	}
	switch format {
	case "", "zip", "tar", "tar.gz", "tgz", "tar.xz", "txz", "deb":
		source.Format = format
	default:
		return nil, fmt.Errorf("unsupported archive type %q", format)
	}
	return source, nil
}

func (r *resolver) httpArchive(namespace string) builtinFunc {
	return func(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name, raw, digest, integrity, prefix, format, build, canonical string
		var urls, patchArgs, commands, windowsCommands stringList
		var buildFile labelText
		var patches labelList
		var strip, remoteStrip int
		var tool string
		if err := starlark.UnpackArgs("http_archive", args, omitNone(kwargs), "name", &name,
			"url?", &raw, "urls?", &urls, "sha256?", &digest, "integrity?", &integrity,
			"strip_prefix?", &prefix, "type?", &format, "canonical_id?", &canonical,
			"build_file_content?", &build, "build_file?", &buildFile, "patches?", &patches,
			"patch_args?", &patchArgs, "patch_strip?", &strip, "patch_tool?", &tool,
			"patch_cmds?", &commands, "patch_cmds_win?", &windowsCommands, "remote_patch_strip?", &remoteStrip); err != nil {
			return nil, err
		}
		if build != "" && buildFile != "" {
			return nil, fmt.Errorf("http_archive @%s: specify only one of build_file and build_file_content", name)
		}
		if !validRepo(name) {
			return nil, fmt.Errorf("invalid repository @%s", name)
		}
		if _, exists := r.imports("")[name]; namespace == "" && exists {
			return nil, fmt.Errorf("duplicate repository @%s", name)
		}
		if raw != "" {
			urls = append([]string{raw}, urls...)
		}
		if len(urls) == 0 {
			return nil, fmt.Errorf("http_archive @%s requires a URL", name)
		}
		source, err := pinnedArchive(urls[0], digest, integrity, prefix, format)
		if err != nil {
			return nil, err
		}
		source.CanonicalID = canonical
		source.NPM, source.Release, source.Mirrors = publicOrigins(source.File, urls)
		full := namespace + name
		if r.pending[full] != nil || r.a.graph.Repositories[full] != nil {
			return nil, fmt.Errorf("duplicate repository @%s", name)
		}
		if namespace == "" {
			r.imports("")[name] = repoImport{name: name}
			r.scopes[name] = r.scopes[""]
		}
		if r.pending == nil {
			r.pending = map[string]func() error{}
		}
		// Extensions can declare hundreds of platform archives. Resolve
		// labels only for the selected ones, in the extension's mapping.
		pkg, _ := thread.Local("package").(string)
		r.pending[full] = func() error {
			work := repoWork{resolver: r}
			read := func(text string) ([]byte, error) {
				l, err := r.a.parseLabelMode(pkg, text, true)
				if err != nil {
					return nil, err
				}
				return work.readFile(labelValue{l}, "auto")
			}
			if buildFile != "" {
				data, err := read(string(buildFile))
				if err != nil {
					return fmt.Errorf("build_file %s: %w", buildFile, err)
				}
				source.Overlay = map[string][]byte{"BUILD.bazel": data}
			} else if build != "" {
				source.Overlay = map[string][]byte{"BUILD.bazel": []byte(build)}
			}
			if len(patches) != 0 {
				if tool != "" && tool != "patch" {
					return fmt.Errorf("unsupported patch_tool %q", tool)
				}
				// Bazel prepends patch_strip; the last -pN wins.
				for _, arg := range patchArgs {
					value, ok := strings.CutPrefix(arg, "-p")
					n, err := strconv.Atoi(value)
					if !ok || err != nil || n < 0 {
						return fmt.Errorf("unsupported patch_args entry %q", arg)
					}
					strip = n
				}
				if strip < 0 {
					return fmt.Errorf("invalid patch_strip %d", strip)
				}
				source.PatchStrip = strip
				for _, text := range patches {
					data, err := read(text)
					if err != nil {
						return fmt.Errorf("patch %s: %w", text, err)
					}
					source.Patches = append(source.Patches, data)
				}
			}
			if len(commands) > 0 {
				source.Override = &overridePatches{Commands: commands, Path: repositoryToolPath(r.a.graph.RepoEnv)}
			}
			repo := &repository{Archive: source}
			if err := repo.materializeArchive(r.a.repositoryCache); err != nil {
				return err
			}
			_, err := r.register(namespace, name, repo)
			return err
		}
		return starlark.None, nil
	}
}

func (r *resolver) registryInput(dir, filename, integrity string) ([]byte, error) {
	if !fs.ValidPath(filename) || filename == "." {
		return nil, fmt.Errorf("%s: invalid registry path %q", dir, filename)
	}
	algorithm, want, err := parseIntegrity(integrity)
	if err != nil {
		return nil, err
	}
	data, err := r.metadata(path.Join(dir, filename))
	if err != nil {
		return nil, err
	}
	sum := algorithm.New()
	sum.Write(data)
	if !bytes.Equal(sum.Sum(nil), want) {
		return nil, fmt.Errorf("%s: %s mismatch for %s", dir, algorithm, filename)
	}
	return data, nil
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
	if src.Type != "" && src.Type != "archive" {
		return nil, fmt.Errorf("%s: unsupported registry source %q", dir, src.Type)
	}
	source, err := pinnedArchive(src.URL, "", src.Integrity, src.StripPrefix, "")
	if err != nil {
		return nil, err
	}
	source.Override = r.pins[name].patches
	// Keep the URL local to the registry, not in a shared graph. A fresh
	// worker can recover it from the same validated source.json.
	source.RegistrySource = r.registryPath(dir + "/source.json")
	if len(src.Overlay) != 0 {
		source.Overlay = make(map[string][]byte, len(src.Overlay))
		for filename, integrity := range src.Overlay {
			data, err := r.registryInput(dir+"/overlay", filename, integrity)
			if err != nil {
				return nil, err
			}
			source.Overlay[filename] = data
		}
	}
	if len(src.Patches) == 0 {
		return source, nil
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
		if err != nil || !ok {
			return nil, fmt.Errorf("%s: invalid patch filename", dir)
		}
		var integrity string
		if err := d.Decode(&integrity); err != nil {
			return nil, err
		}
		patch, err := r.registryInput(dir+"/patches", filename, integrity)
		if err != nil {
			return nil, err
		}
		source.Patches = append(source.Patches, patch)
	}
	return source, nil
}

// Only publish a complete, verified repository. Concurrent requests may
// extract independently, but the first rename wins and future hits need
// neither the distdir nor another decompression pass.
func (r *repository) materializeArchive(c repositoryCache) error {
	if r.archiveReady(c.store.Dir) {
		return nil
	}
	return r.extractArchive(c)
}

func (r *repository) archiveReady(cacheDir string) bool {
	recipe := *r.Archive
	recipe.RegistrySource = "" // the pin, not its location, identifies the tree
	version := "archive-v1"
	// Trees extracted by stock igzip may have ignored trailing bytes.
	if recipe.isGzip() || slices.ContainsFunc(recipe.Additional, (*archiveSource).isGzip) {
		version = "archive-gzip-strict-v1"
	} else if len(recipe.Patches) != 0 || recipe.Override != nil {
		version = "archive-patched-v2"
	}
	r.localRoot = path.Join(cacheDir, "repositories", cache.Key(version, &recipe))
	info, err := os.Stat(r.localRoot)
	return err == nil && info.IsDir()
}

func distPath(file string) (string, error) {
	dist := os.Getenv("BAZEL_DISTDIR")
	if dist == "" || !validPath(file) || path.Base(file) != file {
		return "", fmt.Errorf("expected %q in BAZEL_DISTDIR", file)
	}
	return path.Join(dist, file), nil
}

func (r *repository) extractArchive(c repositoryCache) error {
	temp, err := r.prepareArchive(c)
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	return r.publish(temp)
}

func (r *repository) prepareArchive(c repositoryCache) (string, error) {
	base := path.Dir(r.localRoot)
	if err := os.MkdirAll(base, 0755); err != nil {
		return "", err
	}
	temp, err := os.MkdirTemp(base, ".extract-")
	if err != nil {
		return "", err
	}
	if err := r.populate(temp, c); err != nil {
		os.RemoveAll(temp)
		return "", err
	}
	return temp, nil
}

func (r *repository) populate(temp string, c repositoryCache) error {
	src := r.Archive
	dest := temp
	if src.Output != "" {
		if !validPath(src.Output) {
			return fmt.Errorf("invalid extraction path %q", src.Output)
		}
		dest = path.Join(temp, src.Output)
		if err := os.MkdirAll(dest, 0755); err != nil {
			return err
		}
	}
	if err := r.unpackPrimary(dest, c); err != nil {
		return err
	}
	return src.applyChanges(temp, c)
}

func (src *archiveSource) applyChanges(temp string, c repositoryCache) error {
	if len(src.Additional) > 0 {
		if err := src.unpackAdditional(temp, c); err != nil {
			return err
		}
	}
	// Bazel's http_archive downloads the registry overlays before patching.
	if len(src.Overlay) != 0 || len(src.Files) != 0 || len(src.Deleted) != 0 {
		root, err := os.OpenRoot(temp)
		if err != nil {
			return err
		}
		defer root.Close()
		for name, data := range src.Overlay {
			if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
				return err
			}
			if err := root.WriteFile(name, data, 0644); err != nil {
				return err
			}
		}
		// Deletes apply to the extracted tree. Writes made before a delete
		// have already been removed from Files; later writes recreate it.
		for _, name := range src.Deleted {
			if !validPath(name) {
				return fmt.Errorf("invalid repository deletion %q", name)
			}
			if err := root.RemoveAll(name); err != nil {
				return err
			}
		}
		links := map[string]string{}
		for name, file := range src.Files {
			if file.Link != "" {
				links[name] = file.Link
				continue
			}
			if !validPath(name) {
				return fmt.Errorf("invalid repository file %q", name)
			}
			if file.Directory {
				if err := root.MkdirAll(name, 0755); err != nil {
					return err
				}
				continue
			}
			if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
				return err
			}
			// Replace existing files rather than following archive symlinks
			// or inheriting the previous executable bits.
			if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
				return err
			}
			if file.Blob != "" {
				if err := file.restoreBlob(root, name, c); err != nil {
					return err
				}
				continue
			}
			data, err := file.contents(c)
			if err != nil {
				return err
			}
			if err := root.WriteFile(name, data, 0644|file.Exec&0111); err != nil {
				return err
			}
		}
		if err := restoreRepoLinks(root, links); err != nil {
			return err
		}
	}
	if err := applyPatches(temp, src.File, src.Patches, src.PatchStrip); err != nil {
		return err
	}
	if override := src.Override; override != nil {
		if err := applyPatches(temp, src.File, override.Files, override.Strip); err != nil {
			return err
		}
		for _, script := range override.Commands {
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = temp
			cmd.Env = []string{"PATH=" + override.Path}
			if log, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("patch_cmds %s: %w: %s", src.File, err, log)
			}
		}
	}
	return nil
}

// A repository rule may have exposed the primary snapshot as a path.
// Copy it rather than decompressing it again. The final recipe is still
// self-contained for a worker without that snapshot.
func (r *repository) unpackPrimary(dest string, c repositoryCache) (err error) {
	src := r.Archive
	if (len(src.Files) != 0 || len(src.Additional) != 0 || len(src.Deleted) != 0) && len(src.Patches) == 0 && src.Override == nil && len(src.Overlay) == 0 {
		base := *src
		base.Files, base.Additional, base.Deleted = nil, nil, nil
		snapshot := repository{Archive: &base}
		if snapshot.archiveReady(c.store.Dir) {
			if c.progress != nil {
				defer c.progress.Activity("Copying " + src.File)()
			}
			return os.CopyFS(dest, os.DirFS(path.Join(snapshot.localRoot, base.Output)))
		}
	}
	var prefetch *tarPrefetch
	if (src.isXZ() || r.TarZstd != "") && c.jobs > 1 && r.localRoot != "" {
		prefetch = &tarPrefetch{final: path.Join(r.localRoot, src.Output)}
		defer func() { prefetch.finish(c.store.Dir, err == nil) }()
	}
	if r.TarZstd != "" {
		if ok, err := src.restoreSnapshot(dest, c, r.TarZstd, prefetch); ok || err != nil {
			return err
		}
	}
	return src.unpack(dest, c, prefetch)
}

// A rules_ts repository adds one archive per native platform. Reserve
// disjoint directories before starting workers; never traverse a symlink
// from the primary archive or overwrite one of its members.
func (src *archiveSource) unpackAdditional(dir string, c repositoryCache) error {
	for i, part := range src.Additional {
		if part == nil || !validPath(part.Output) {
			return fmt.Errorf("invalid additional archive destination")
		}
		for _, prev := range src.Additional[:i] {
			if strings.HasPrefix(part.Output+"/", prev.Output+"/") {
				return fmt.Errorf("overlapping extraction path %q", part.Output)
			}
		}
		parent := dir
		for component := range strings.SplitSeq(path.Dir(part.Output), "/") {
			parent = path.Join(parent, component)
			if err := os.Mkdir(parent, 0755); err != nil {
				info, statErr := os.Lstat(parent)
				if statErr != nil || !info.IsDir() {
					return fmt.Errorf("invalid extraction parent for %q: %w", part.Output, err)
				}
			}
		}
		if err := os.Mkdir(path.Join(dir, part.Output), 0755); err != nil {
			return fmt.Errorf("cannot extract %s into %q: %w", part.File, part.Output, err)
		}
	}
	workers := max(1, min(c.jobs, 8, len(src.Additional)))
	c.jobs /= workers
	return parallelInputs(len(src.Additional), workers, func(i int) error {
		part := src.Additional[i]
		return part.unpack(path.Join(dir, part.Output), c, nil)
	})
}

func (src *archiveSource) unpack(dest string, c repositoryCache, prefetch *tarPrefetch) error {
	if src.RegistrySource == "" || src.NPM != "" {
		file, err := c.downloadPath(&downloadedFile{File: src.File, Release: src.Release, NPM: src.NPM, Mirrors: src.Mirrors, SHA256: src.SHA256, Integrity: src.Integrity})
		if err != nil {
			return err
		}
		return src.unpackFile(file, dest, c, prefetch)
	}
	// Hash while extracting, including for large archives. On a collision
	// discard every partial member before trying the next candidate.
	var mismatch error
	locals := src.registryCandidates()
	for i := 0; ; i++ {
		var file string
		if i < len(locals) {
			file = locals[i]
			if _, err := os.Stat(file); os.IsNotExist(err) {
				continue
			}
		} else {
			var err error
			file, err = c.registryArchive(src, i > len(locals))
			if err != nil {
				return errors.Join(mismatch, err)
			}
		}
		err := src.unpackFile(file, dest, c, prefetch)
		if !errors.Is(err, errArchiveChecksum) || i > len(locals) {
			return err
		}
		mismatch = errors.Join(mismatch, err)
		if err := src.resetExtraction(dest, c, prefetch); err != nil {
			return err
		}
	}
}

var errArchiveChecksum = errors.New("mismatch")

func (src *archiveSource) unpackFile(file, dest string, c repositoryCache, prefetch *tarPrefetch) error {
	if c.progress != nil {
		defer c.progress.Activity("Extracting " + src.File)()
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	algorithm := crypto.SHA256
	want, err := hex.DecodeString(src.SHA256)
	if src.Integrity != "" {
		algorithm, want, err = parseIntegrity(src.Integrity)
	}
	if err != nil {
		return err
	}
	sum := algorithm.New()
	stream := io.TeeReader(f, sum)
	var extractErr error
	var snapshot *tarSnapshot
	if strings.HasSuffix(src.archiveName(), ".deb") {
		extractErr = src.extractDeb(stream, dest)
	} else if src.Format == "zip" || src.Format == "" && strings.HasSuffix(src.File, ".zip") {
		extractErr = src.extractZip(stream, dest)
	} else {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		var decoder *exec.Cmd
		if src.isXZ() {
			if info.Size() >= 2<<20 {
				snapshot = startSnapshot(c.store)
			}
			decoder = exec.Command("xz", "--decompress", "--stdout", "--format=xz", "--memlimit-decompress=256MiB")
		} else if src.isGzip() && info.Size() >= 8<<20 {
			if src.gzipTool() {
				snapshot = startSnapshot(c.store)
			}
			if c.jobs > 1 {
				decoder = gzipDecoder(f, info.Size())
			}
		}
		if decoder != nil {
			extractErr = src.extractCommand(decoder, stream, dest, snapshot, prefetch)
		} else {
			extractErr = src.extract(stream, dest, c.jobs > 1 && info.Size() >= 512<<10, snapshot)
		}
	}
	_, err = io.Copy(io.Discard, stream)
	if err == nil && !bytes.Equal(sum.Sum(nil), want) {
		err = fmt.Errorf("%s %w for %s at %s (got %x, want %x)", algorithm, errArchiveChecksum, src.File, file, sum.Sum(nil), want)
	}
	if snapshot != nil {
		snapshot.finish(src, c, err == nil && extractErr == nil)
	}
	if err != nil {
		return err
	}
	return extractErr
}

// ISA-L helps most on large, already compressed assets such as worker
// JARs. Keep high-expansion SDKs in-process instead of piping hundreds of
// MiB back from a child. ISIZE is only a scheduling hint (last member,
// modulo 2^32), never a limit or a substitute for either checksum.
func gzipDecoder(f *os.File, size int64) *exec.Cmd {
	var footer [4]byte
	if _, err := f.ReadAt(footer[:], size-4); err != nil {
		return nil
	}
	expanded := int64(binary.LittleEndian.Uint32(footer[:]))
	if expanded == 0 || expanded%512 != 0 || expanded > 3*size {
		return nil
	}
	// Only the strict CLI rejects trailing data after the last member.
	tool, err := exec.LookPath("fazel-igzip")
	if err != nil {
		return nil
	}
	return exec.Command(tool, "-dc")
}

func (s *archiveSource) member(raw string) (string, error) {
	name := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")
	if name == "" && raw == "./" {
		return "", nil
	}
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("invalid archive member %q", raw)
	}
	if s.Prefix != "" {
		var ok bool
		name, ok = strings.CutPrefix(name, s.Prefix+"/")
		if !ok {
			return "", nil
		}
	}
	return name, nil
}

// ZIP needs random access to the exact bytes being hashed. Spool a private
// snapshot rather than retaining a potentially large archive in memory.
func (s *archiveSource) extractZip(stream io.Reader, dir string) error {
	tmp, err := os.CreateTemp(path.Dir(dir), ".zip-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	size, err := io.Copy(tmp, stream)
	if err != nil {
		return err
	}
	z, err := zip.NewReader(tmp, size)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	buf := make([]byte, 64<<10)
	files := 0
	for _, entry := range z.File {
		name, err := s.member(entry.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		mode := entry.Mode()
		if mode.IsDir() {
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("unsupported archive member %q (%s)", name, mode)
		}
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		in, err := entry.Open()
		if err != nil {
			return err
		}
		err = writeMember(root, name, mode, in, buf)
		in.Close()
		if err != nil {
			return err
		}
		files++
	}
	if files == 0 {
		return fmt.Errorf("%s: no files for strip_prefix %q", s.File, s.Prefix)
	}
	return nil
}

func writeMember(parent *os.Root, name string, mode os.FileMode, src io.Reader, buf []byte) error {
	f, err := parent.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644|mode&0111)
	if err != nil {
		return err
	}
	// Hide File.ReadFrom so CopyBuffer uses the shared buffer.
	_, copyErr := io.CopyBuffer(struct{ io.Writer }{f}, src, buf)
	err = f.Close()
	if copyErr != nil {
		return copyErr
	}
	return err
}

func (s *archiveSource) archiveName() string {
	if s.Format != "" {
		return "." + s.Format
	}
	return s.File
}

func (s *archiveSource) isXZ() bool {
	name := s.archiveName()
	return strings.HasSuffix(name, ".tar.xz") || strings.HasSuffix(name, ".txz")
}

func (s *archiveSource) isGzip() bool {
	if s == nil {
		return false
	}
	name := s.archiveName()
	return strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz")
}

// Tool hubs unpack release binaries into subdirectories and expose them
// through symlinks. Restoring those links needs the actual executable.
// Avoid recompressing registry source trees and npm packages in bulk.
func (s *archiveSource) gzipTool() bool {
	return s.Output != "" && s.Release != "" && s.isGzip()
}

func (s *archiveSource) extract(stream io.Reader, dir string, pipeline bool, snapshot *tarSnapshot) error {
	switch {
	case s.isGzip():
		gz, err := gzip.NewReader(stream)
		if err != nil {
			return err
		}
		defer gz.Close()
		stream = gz
		if pipeline {
			// Overlap decompression with filesystem writes. Transfer several
			// DEFLATE windows per handoff instead of blocking on tar headers.
			const block = 256 << 10
			r, w := io.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				out := bufio.NewWriterSize(w, block)
				_, err := out.ReadFrom(gz)
				if err == nil {
					err = out.Flush()
				}
				w.CloseWithError(err)
			}()
			defer func() {
				r.Close()
				<-done // the caller resumes hashing the compressed input
			}()
			stream = bufio.NewReaderSize(r, block)
		}
	case strings.HasSuffix(s.archiveName(), ".tar"):
	default:
		return fmt.Errorf("unsupported archive type: %s", s.File)
	}
	if snapshot != nil {
		stream = io.TeeReader(stream, snapshot)
	}
	return s.extractTar(stream, dir, nil)
}

func (s *archiveSource) extractTar(stream io.Reader, dir string, prefetch *tarPrefetch) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(stream)
	var links []struct{ name, target string }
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
		// archive/tar consumes per-file PAX records but returns global
		// metadata (e.g. git archive's commit ID) as a separate header.
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, err := s.member(h.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeSymlink:
			// Add links only after all regular members. An archive member
			// must never redirect extraction of a subsequent file.
			if path.IsAbs(h.Linkname) || !fs.ValidPath(path.Join(path.Dir(name), h.Linkname)) {
				return fmt.Errorf("invalid archive link %q -> %q", name, h.Linkname)
			}
			if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
				return err
			}
			links = append(links, struct{ name, target string }{name, h.Linkname})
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
			if err := writeMember(parent, path.Base(name), os.FileMode(h.Mode), tr, buf); err != nil {
				return err
			}
			if prefetch != nil && prefetch.done == nil && h.Size >= 16<<20 && h.Mode&0111 != 0 {
				prefetch.start(root, name)
			}
			files++
		default:
			return fmt.Errorf("unsupported archive member %q (type %c)", name, h.Typeflag)
		}
	}
	// Bats links to a sibling test directory. Only accept aliases to real
	// subtrees without links, so traversal can't recurse through an ancestor
	// or a second alias. Record the physical targets before creating links.
	linkParents := make(map[string]bool)
	for _, link := range links {
		for dir := path.Dir(link.name); !linkParents[dir]; dir = path.Dir(dir) {
			linkParents[dir] = true
		}
	}
	dirTargets := make(map[string]fs.FileInfo)
	for _, link := range links {
		dest := path.Join(path.Dir(link.name), link.target)
		if !linkParents[dest] {
			if info, err := root.Stat(dest); err == nil && info.IsDir() {
				dirTargets[link.name] = info
			}
		}
	}
	for _, link := range links {
		if err := root.Symlink(link.target, link.name); err != nil {
			return err
		}
	}
	// Check the chain within the stripped archive. Some releases (tar.bzl)
	// omit the target of an unused example link. Like Bazel, leave the
	// link dangling until a consumer actually requests that file.
	for _, link := range links {
		info, err := root.Stat(link.name)
		if os.IsNotExist(err) {
			continue
		}
		if dest := dirTargets[link.name]; err == nil && dest != nil && os.SameFile(info, dest) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("invalid archive link %q -> %q", link.name, link.target)
		}
	}
	if files == 0 {
		return fmt.Errorf("%s: no files for strip_prefix %q", s.File, s.Prefix)
	}
	_, err = io.Copy(io.Discard, stream)
	return err
}

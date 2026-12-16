package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Each extension and repository implementation has a private working
// directory. Extensions that only declare repositories never need one.
type repoWork struct {
	*resolver
	name          string
	environ       stringList
	root          *os.Root
	files         map[string]repoFile
	dirs          map[string]bool // parent directories of buffered files
	archive       *archiveSource
	probe         *archiveProbe
	walk          *os.Root
	walked        bool // retain the observation after closing the private extraction
	snapshots     map[string]bool
	commandTree   *archiveCommand
	metadata      map[string]metadataFile
	downloads     map[string]*downloadedFile
	sources       map[string]repoSource
	workdirs      map[string]string
	exportsRoot   bool
	inputs        repoInputs
	dynamicInputs bool
	module        bool
	endStatus     func()
	transfers     sync.WaitGroup
	slots         chan struct{}
}

func (w *repoWork) open() error {
	if w.archive != nil {
		return fmt.Errorf("operation requires a writable repository after download_and_extract")
	}
	if w.root != nil {
		return nil
	}
	dir, err := w.scratchDir()
	if err != nil {
		return err
	}
	w.root, err = os.OpenRoot(dir)
	if err != nil {
		os.RemoveAll(dir)
		return err
	}
	for name, file := range w.files {
		if err := w.root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		if file.Download != nil {
			if err := file.stageDownload(filepath.Join(dir, name), 0644|file.Exec, w.a.repositoryCache); err != nil {
				return err
			}
			continue
		}
		if err := w.root.WriteFile(name, file.Data, 0644|file.Exec); err != nil {
			return err
		}
	}
	w.files, w.dirs = nil, nil
	return nil
}

// Configuration files such as go.env embed the absolute scratch path.
// Prefer a stable name so identical inputs still match after a BUILD edit.
// Never open an existing directory, even after a crash or a concurrent build.
func (w *repoWork) scratchDir() (string, error) {
	if w.name != "" {
		key := cache.Key("repo-work", []string{w.a.store.Dir, w.name})
		dir := filepath.Join(os.TempDir(), "fazel-repo-"+key[:24])
		if err := os.Mkdir(dir, 0700); err == nil {
			return dir, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
	return os.MkdirTemp("", "fazel-repo-*")
}

func (w *repoWork) close() {
	w.transfers.Wait()
	w.closeWalk()
	for _, dir := range w.workdirs {
		os.RemoveAll(dir)
	}
	if w.probe != nil {
		w.probe.discard()
	}
	if w.endStatus != nil {
		w.endStatus()
	}
	w.closeRoot()
}

func (w *repoWork) closeRoot() {
	if w.root != nil {
		dir := w.root.Name()
		w.root.Close()
		w.root = nil
		if w.exportsRoot {
			// A later rule may use a writable cache named in a generated
			// configuration (Gazelle's go.env). Keep the private directory
			// alive until analysis finishes, separate from published files.
			w.a.repoScratch = append(w.a.repoScratch, dir)
			w.exportsRoot = false
		} else {
			os.RemoveAll(dir)
		}
	}
}

func (w *repoWork) context(kind string, fields starlark.StringDict) *starlarkstruct.Struct {
	env := starlark.NewDict(len(w.environ))
	for _, key := range w.environ {
		w.a.graph.RepoEnv[key] = environmentKey(key)
		if value, ok := os.LookupEnv(key); ok {
			env.SetKey(starlark.String(key), starlark.String(value))
		}
	}
	env.Freeze()
	fields["os"] = record("os", starlark.StringDict{
		"name": starlark.String(runtime.GOOS), "arch": starlark.String(runtime.GOARCH), "environ": &repoEnvironment{env, w},
	})
	w.module = kind == "module_ctx"
	if !w.module {
		fields["workspace_root"] = workspacePath{work: w}
	}
	fields["file"] = starlark.NewBuiltin("file", w.file)
	fields["download"] = starlark.NewBuiltin("download", w.download)
	fields["which"] = starlark.NewBuiltin("which", w.which)
	fields["path"] = starlark.NewBuiltin("path", w.repoPath)
	fields["execute"] = starlark.NewBuiltin("execute", w.execute)
	fields["read"] = starlark.NewBuiltin("read", w.read)
	fields["getenv"] = starlark.NewBuiltin("getenv", w.getenv)
	fields["watch"] = starlark.NewBuiltin("watch", w.watch)
	fields["report_progress"] = starlark.NewBuiltin("report_progress", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var status string
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "status?", &status); err != nil {
			return nil, err
		}
		if w.endStatus != nil {
			w.endStatus()
			w.endStatus = nil
		}
		if status != "" && w.a.progress != nil {
			w.endStatus = w.a.progress.Activity(status)
		}
		return starlark.None, nil
	})
	return record(kind, fields)
}

// Keep the pinned archive and subsequent file writes as a compact recipe.
// A graph hit on a new machine reconstructs the SDK from its own distdir
// instead of sending the expanded binaries through the analysis cache.
func (w *repoWork) downloadAndExtract(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var url starlark.Value
	var output, digest, format, prefix, integrity, canonical string
	var auth, headers *starlark.Dict
	if len(args) > 5 {
		return nil, fmt.Errorf("download_and_extract supports at most five positional arguments")
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "url", &url, "output?", &output, "sha256?", &digest,
		"type?", &format, "stripPrefix?", &prefix, "auth?", &auth, "headers?", &headers, "integrity?", &integrity, "canonical_id?", &canonical); err != nil {
		return nil, err
	}
	if w.root != nil {
		// Merely asking for ctx.path before extracting (download_utils)
		// opens a scratch directory. Only switch to an immutable recipe
		// if doing so cannot drop earlier writes or pending downloads.
		w.transfers.Wait()
		entries, err := os.ReadDir(w.root.Name())
		if err != nil {
			return nil, err
		}
		if w.commandTree != nil || len(entries) != 0 {
			return nil, fmt.Errorf("download_and_extract requires an archive-backed repository")
		}
		w.closeRoot()
	}
	// Buffered files can share a parent with the extraction directory,
	// but cannot be inside it or block creation of one of its parents.
	for name, file := range w.files {
		if file.Download != nil {
			return nil, fmt.Errorf("download_and_extract requires an archive-backed repository")
		}
		if output == "" || strings.HasPrefix(output+"/", name+"/") || strings.HasPrefix(name, output+"/") {
			return nil, fmt.Errorf("extraction path %q overlaps repository file %q", output, name)
		}
	}
	if output != "" && !validPath(output) {
		return nil, fmt.Errorf("invalid extraction path %q", output)
	}
	urls, err := downloadURLs(url)
	if err != nil {
		return nil, err
	}
	src, err := pinnedArchive(urls[0], digest, integrity, prefix, format)
	if err != nil {
		return nil, err
	}
	src.Output = output
	if publicDownload(auth, headers) {
		src.NPM, src.Release, src.Mirrors = publicOrigins(src.File, urls)
	}
	// Separate extracted trees even when the basename and checksum match.
	src.CanonicalID = canonical
	if w.archive == nil {
		src.Files = w.files
		if src.Files == nil {
			src.Files = map[string]repoFile{}
		}
		w.files = nil
		w.archive = src
	} else {
		if output == "" || len(w.archive.Files) != 0 || len(w.archive.Deleted) != 0 {
			return nil, fmt.Errorf("additional archives require a new output directory before file writes")
		}
		w.closeWalk()
		w.archive.Additional = append(w.archive.Additional, src)
	}
	return downloadResult(src.SHA256, src.Integrity), nil
}

func (w *repoWork) file(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value
	var content string
	executable := true
	if err := starlark.UnpackArgs("file", args, kwargs, "path", &value, "content?", &content, "executable?", &executable); err != nil {
		return nil, err
	}
	return w.writeFile(value, content, executable)
}

func (w *repoWork) symlink(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var from, to starlark.Value
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 2, &from, &to); err != nil {
		return nil, err
	}
	target, err := w.relativePath(from)
	if err != nil {
		return nil, err
	}
	name, err := w.relativePath(to)
	if err != nil {
		return nil, err
	}
	// Bazel resolves both arguments from the repository root. Store a
	// relative link so publishing or restoring the tree never breaks it.
	link, err := filepath.Rel(path.Dir(name), target)
	if err != nil {
		return nil, err
	}
	if w.archive != nil {
		if _, exists := w.archive.Files[name]; exists {
			return nil, fmt.Errorf("repository entry %s already exists", name)
		}
		w.archive.Files[name] = repoFile{Link: link}
		if w.walk != nil {
			return starlark.None, repoLink(w.walk, name, link)
		}
		return starlark.None, nil
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	return starlark.None, repoLink(w.root, name, link)
}

func repoLink(root *os.Root, name, link string) error {
	if !validPath(name) || path.IsAbs(link) || path.Clean(link) != link || !validPath(path.Join(path.Dir(name), link)) {
		return fmt.Errorf("invalid repository link %q -> %q", name, link)
	}
	if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
		return err
	}
	return root.Symlink(link, name)
}

// Install links last, so no regular file can be written through one.
func restoreRepoLinks(root *os.Root, links map[string]string) error {
	for name, link := range links {
		if err := repoLink(root, name, link); err != nil {
			return err
		}
	}
	for name, link := range links {
		info, err := root.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("repository link %q -> %q must resolve to a file in the repository", name, link)
		}
	}
	return nil
}

func (w *repoWork) template(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var output, template starlark.Value
	var substitutions *starlark.Dict
	executable, watch := true, "auto"
	if len(args) > 4 {
		return nil, fmt.Errorf("template supports at most four positional arguments")
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "path", &output, "template", &template,
		"substitutions?", &substitutions, "executable?", &executable, "watch_template?", &watch); err != nil {
		return nil, err
	}
	data, err := w.readFile(template, watch)
	if err != nil {
		return nil, err
	}
	content := string(data)
	if substitutions != nil {
		// Bazel performs literal replacements in dictionary insertion order.
		for _, pair := range substitutions.Items() {
			key, keyOK := starlark.AsString(pair[0])
			value, valueOK := starlark.AsString(pair[1])
			if !keyOK || !valueOK {
				return nil, fmt.Errorf("expected string substitutions")
			}
			content = strings.ReplaceAll(content, key, value)
		}
	}
	return w.writeFile(output, content, executable)
}

func (w *repoWork) writeFile(value starlark.Value, content string, executable bool) (starlark.Value, error) {
	name, err := w.relativePath(value)
	if err != nil {
		return nil, err
	}
	return w.writeData(name, []byte(content), executable)
}

func (w *repoWork) writeData(name string, data []byte, executable bool) (starlark.Value, error) {
	file := repoFile{Data: data}
	if executable {
		file.Exec = 0111
	}
	if w.archive != nil {
		w.archive.Files[name] = file
		if w.walk != nil {
			if err := w.walk.MkdirAll(path.Dir(name), 0755); err != nil {
				return nil, err
			}
			if err := w.walk.Remove(name); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			return starlark.None, w.walk.WriteFile(name, file.Data, 0644|file.Exec)
		}
		return starlark.None, nil
	}
	if w.root == nil {
		return starlark.None, w.bufferFile(name, file)
	}
	if err := w.root.MkdirAll(path.Dir(name), 0755); err != nil {
		return nil, err
	}
	// Replace the entry so an earlier write cannot supply its mode.
	if bytes.Contains(data, []byte(w.root.Name())) {
		w.exportsRoot = true
		w.dynamicInputs = true
	}
	if err := w.root.Remove(name); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return starlark.None, w.root.WriteFile(name, file.Data, 0644|file.Exec)
}

// Hubs generate a BUILD and .bzl pair per tool. Keep them in memory until
// something needs a filesystem path. Detect conflicts even if the repository
// is only used for analysis and never written to disk.
func (w *repoWork) bufferFile(name string, file repoFile) error {
	if w.dirs[name] {
		return fmt.Errorf("repository path %s is a directory", name)
	}
	if file.Download != nil {
		if _, exists := w.files[name]; exists {
			return fmt.Errorf("repository entry %s already exists", name)
		}
	}
	for i := 0; i < len(name); i++ {
		if name[i] != '/' {
			continue
		}
		dir := name[:i]
		if _, exists := w.files[dir]; exists {
			return fmt.Errorf("repository path %s is not a directory", dir)
		}
		if w.dirs == nil {
			w.dirs = make(map[string]bool)
		}
		w.dirs[dir] = true
	}
	if w.files == nil {
		w.files = make(map[string]repoFile)
	}
	w.files[name] = file
	return nil
}

func (w *repoWork) read(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value
	watch := "auto"
	if len(args) > 1 {
		return nil, fmt.Errorf("read accepts at most one positional argument")
	}
	if err := starlark.UnpackArgs("read", args, kwargs, "path", &value, "watch?", &watch); err != nil {
		return nil, err
	}
	data, err := w.readFile(value, watch)
	return starlark.String(data), err
}

func (w *repoWork) readFile(value starlark.Value, watch string) ([]byte, error) {
	if watch != "auto" && watch != "yes" && watch != "no" {
		return nil, fmt.Errorf("invalid watch mode %q: want 'yes', 'no', or 'auto'", watch)
	}
	// Bazel 7 also watches the resolution of a Label to a path. A "no"
	// read cannot undo that implicit watch (or a separate explicit watch).
	if _, label := value.(labelValue); label && !strings.HasPrefix(w.a.bazelVersion, "9.") {
		watch = "auto"
	}
	if text, ok := starlark.AsString(value); ok && filepath.IsAbs(text) {
		if w.root != nil && strings.HasPrefix(text, w.root.Name()+"/") {
			value = starlark.String(strings.TrimPrefix(text, w.root.Name()+"/"))
		} else {
			src, err := w.absoluteSource(text)
			if err != nil {
				return nil, err
			}
			value = src
		}
	}
	if src, ok := value.(repoSource); ok {
		value = src.label
	}
	if src, ok := value.(workspacePath); ok {
		data, err := os.ReadFile(src.name)
		if err != nil {
			return nil, err
		}
		if watch != "no" {
			w.trackSource(src.name, cache.Digest(data))
		} else {
			w.dynamicInputs = true
		}
		return data, nil
	}
	if l, ok := value.(labelValue); ok {
		// A module can supply a tag without any of its source files having
		// been loaded yet. Materialize it only if the extension reads it.
		if repo, _ := splitRepository(l.pkg); repo != "" {
			if _, err := w.materialize(repo, repo); err != nil {
				return nil, err
			}
		}
		// As with repository_ctx.path, read the file without resolving a
		// BUILD target. Track its actual contents for graph validation.
		name := path.Join(l.pkg, l.name)
		data, err := w.a.graph.Repositories.readFile(name)
		if err != nil {
			return nil, err
		}
		if watch != "no" {
			w.trackSource(name, cache.Digest(data))
		} else {
			w.dynamicInputs = true
		}
		return data, nil
	}
	name, err := w.relativePath(value)
	if err != nil {
		return nil, err
	}
	if watch == "yes" {
		return nil, fmt.Errorf("attempted to watch path under working directory: %s", name)
	}
	// Reading a buffered checksum list need not allocate a writable tree.
	if file, ok := w.files[name]; ok && file.Download == nil {
		return file.Data, nil
	}
	if w.archive != nil {
		return w.inspectArchive(name, "read")
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w.root.ReadFile(name)
}

// Keep paths inside the repository distinct from executable tool labels.
type repoPath struct {
	work *repoWork
	dir  string
	name string
}

func (p repoPath) Type() string { return "path" }
func (p repoPath) String() string {
	if probe := p.work.probe; probe != nil && p.dir == probe.base.localRoot {
		probe.exposed = true
	}
	return filepath.Join(p.dir, p.name)
}
func (p repoPath) Freeze()               {}
func (p repoPath) Truth() starlark.Bool  { return true }
func (p repoPath) Hash() (uint32, error) { return starlark.String(filepath.Join(p.dir, p.name)).Hash() }
func (p repoPath) AttrNames() []string {
	return []string{"basename", "dirname", "exists", "get_child", "is_dir", "readdir"}
}
func (p repoPath) Attr(name string) (starlark.Value, error) {
	switch name {
	case "basename":
		return starlark.String(filepath.Base(filepath.Join(p.dir, p.name))), nil
	case "dirname":
		if p.name == "" {
			return parentPath(p.String()).Attr(name)
		}
		p.name = filepath.Dir(p.name)
		if p.name == "." {
			p.name = ""
		}
		return p, nil
	case "get_child":
		return starlark.NewBuiltin(name, getChild).BindReceiver(p), nil
	case "readdir":
		return starlark.NewBuiltin(name, p.readDir), nil
	case "exists", "is_dir":
		if p.name == "" {
			return starlark.True, nil
		}
		if p.work.walk != nil {
			kind, err := pathKind(p.work.walk.Stat(p.name))
			return kind.matches(name), err
		}
		if p.work.archive != nil {
			data, err := p.work.inspectArchive(p.name, "kind")
			if err != nil || len(data) == 0 {
				return starlark.False, err
			}
			return repoPathKind(data[0]).matches(name), nil
		}
		kind, err := pathKind(p.work.root.Stat(p.name))
		return kind.matches(name), err
	}
	return nil, nil
}

func (p repoPath) readDir(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	watch := "auto"
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "watch?", &watch); err != nil {
		return nil, err
	}
	if watch != "auto" && watch != "no" {
		return nil, fmt.Errorf("cannot watch a directory inside the repository")
	}
	root := p.work.root
	if p.work.archive != nil {
		if err := p.work.beginWalk(); err != nil {
			return nil, err
		}
		root = p.work.walk
	}
	entries, err := fs.ReadDir(root.FS(), path.Clean(p.name))
	if err != nil {
		return nil, err
	}
	children := make([]starlark.Value, len(entries))
	for i, entry := range entries {
		children[i] = repoPath{p.work, p.dir, path.Join(p.name, entry.Name())}
	}
	return starlark.NewList(children), nil
}

func validRepoFile(name string) bool {
	// Gazelle's file:// proxy and config_inputs escape uppercase letters
	// as ! followed by lowercase. Preserve the spelling on disk.
	return validPath(strings.ReplaceAll(name, "!", "_"))
}

func (w *repoWork) relativePath(value starlark.Value) (string, error) {
	if p, ok := value.(repoPath); ok && p.work == w && p.name != "" {
		return p.name, nil
	}
	if name, ok := starlark.AsString(value); ok {
		// Some generators return paths like "./booklist.json". Strip
		// current-directory prefixes without resolving parent traversals.
		for strings.HasPrefix(name, "./") {
			name = name[2:]
		}
		if validRepoFile(name) {
			return name, nil
		}
	}
	return "", fmt.Errorf("invalid repository path %s", value)
}

func (repos repositories) toolDigest(name, cacheDir string) (string, error) {
	filename := repos.sourcePath(name)
	info, err := os.Stat(filename)
	repo, rel := splitRepository(name)
	r := repos[repo]
	if os.IsNotExist(err) && r != nil {
		// On a fresh graph hit a pinned tool can also be an action input.
		// Its first use will verify the staged bytes against this digest.
		if in, ok := r.Deferred[rel]; ok && r.unpack != nil && in.Mode.IsRegular() && in.Mode&0111 != 0 {
			return in.Digest, nil
		}
		if file := r.Generated[rel]; r.download != nil && file.Download != nil && file.Exec&0111 != 0 {
			return file.Download.SHA256, nil
		}
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return "", fmt.Errorf("expected executable repository tool: %s", filename)
	}
	if r == nil || r.localRoot == "" {
		cacheDir = ""
	}
	digest, err := fileDigest(filename, info, cacheDir)
	if err == nil && r != nil {
		if pin := r.Generated[rel].Download; pin != nil && pin.SHA256 != digest {
			return "", fmt.Errorf("%s: SHA-256 mismatch for %s", name, pin.File)
		}
	}
	return digest, err
}

func (w *repoWork) repoPath(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value
	if err := starlark.UnpackArgs("path", args, kwargs, "path", &value); err != nil {
		return nil, err
	}
	if l, ok := value.(labelValue); ok {
		src, err := w.source(l)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(w.a.bazelVersion, "9.") {
			if _, err := src.observe(); err != nil {
				return nil, err
			}
		}
		if w.sources == nil {
			w.sources = make(map[string]repoSource)
		}
		w.sources[src.filename] = src
		return src, nil
	}
	if text, ok := starlark.AsString(value); ok && filepath.IsAbs(text) {
		return w.absoluteSource(text)
	}
	var name string
	if value != starlark.String("") && value != starlark.String(".") {
		var err error
		name, err = w.relativePath(value)
		if err != nil {
			return nil, err
		}
	}
	if w.archive != nil {
		var repo *repository
		if p := w.primary(); p != nil {
			repo = &p.base
		} else {
			var err error
			repo, err = w.finish()
			if err != nil {
				return nil, err
			}
		}
		if w.snapshots == nil {
			w.snapshots = map[string]bool{}
		}
		w.snapshots[repo.localRoot] = true
		return repoPath{w, repo.localRoot, name}, nil
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	return repoPath{w, w.root.Name(), name}, nil
}

func (w *repoWork) resolveTool(l labelValue) (string, error) {
	src, err := w.source(l)
	if err != nil {
		return "", err
	}
	name := path.Join(l.pkg, l.name)
	if w.a.graph.RepoTools == nil {
		w.a.graph.RepoTools = map[string]string{}
	}
	if _, seen := w.a.graph.RepoTools[name]; !seen {
		digest, err := w.a.graph.Repositories.toolDigest(name, w.a.store.Dir)
		if err != nil {
			return "", err
		}
		w.a.graph.RepoTools[name] = digest
	}
	w.inputs.Tools = append(w.inputs.Tools, repoToolInput{l.pkg, l.name, w.a.graph.RepoTools[name]})
	return src.filename, nil
}

// A repository tool may build from a pinned dependency's root. Share a
// private copy between calls in this rule, never a writable cached tree.
func (w *repoWork) workingCopy(dir string) (string, error) {
	if private := w.workdirs[dir]; private != "" {
		return private, nil
	}
	for name, r := range w.a.graph.Repositories {
		if r.localRoot != dir || !r.Archive.pinned() {
			continue
		}
		private, err := os.MkdirTemp("", "fazel-repo-cwd-*")
		if err != nil {
			return "", err
		}
		if w.workdirs == nil {
			w.workdirs = map[string]string{}
		}
		w.workdirs[dir] = private
		w.trackTree(name)
		return private, os.CopyFS(private, os.DirFS(dir))
	}
	return "", fmt.Errorf("unsupported repository working directory %q", dir)
}

// A rule may interpolate ctx.path(label) into a shell command or an
// environment value. Track the source just as for a direct path argument.
func (w *repoWork) observeCommandPaths(text string) error {
	for filename, src := range w.sources {
		if strings.Contains(text, filename) {
			if _, err := src.observe(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Gazelle derives GOPATH and GOCACHE from the directory containing go.env.
// That directory is an immutable, shared generated repository. Give the
// extension and its repository tools a common private cache instead. Host
// cache settings and paths already in a rule's scratch tree pass through.
func (w *repoWork) goCacheAssignment(assignment string) (string, error) {
	key, dir, ok := strings.Cut(assignment, "=")
	if !ok || key != "GOPATH" && key != "GOCACHE" && key != "GOMODCACHE" {
		return assignment, nil
	}
	if !strings.HasPrefix(dir, filepath.Join(w.a.store.Dir, "repositories")+"/") || filepath.Clean(dir) != dir {
		return assignment, nil
	}
	for name, repo := range w.a.graph.Repositories {
		root := repo.localRoot
		if repo.Generated == nil || root == "" || dir != root && !strings.HasPrefix(dir, root+"/") {
			continue
		}
		w.trackTree(name)
		private := w.goCaches[root]
		if private == "" {
			var err error
			private, err = os.MkdirTemp("", "fazel-repo-go-*")
			if err != nil {
				return "", err
			}
			if w.goCaches == nil {
				w.goCaches = make(map[string]string)
			}
			w.goCaches[root] = private
			w.a.repoScratch = append(w.a.repoScratch, private)
		}
		return key + "=" + private + strings.TrimPrefix(dir, root), nil
	}
	return assignment, nil
}

func removeRepoScratch(dir string) {
	if err := os.RemoveAll(dir); !os.IsPermission(err) {
		return
	}
	// Go makes downloaded module directories read-only. Restore owner
	// access only inside the private tree, without following symlinks.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			return root.Chmod(name, 0700)
		}
		return err
	})
	os.RemoveAll(dir)
}

func (w *repoWork) execute(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var arguments *starlark.List
	var environment *starlark.Dict
	var dir string
	timeout := 600
	quiet := true
	if err := starlark.UnpackArgs("execute", args, kwargs, "arguments", &arguments, "timeout?", &timeout,
		"environment?", &environment, "quiet?", &quiet, "working_directory??", &dir); err != nil {
		return nil, err
	}
	if arguments.Len() == 0 || timeout <= 0 {
		return nil, fmt.Errorf("execute requires a command and positive timeout")
	}
	var tool string
	var err error
	switch v := arguments.Index(0).(type) {
	case repoSource:
		tool, err = w.resolveTool(v.label)
	case labelValue:
		tool, err = w.resolveTool(v)
	case repoExecutable:
		tool = v.String()
	case starlark.String:
		if filepath.IsAbs(string(v)) && string(v) != os.Getenv("BAZEL_SH") {
			src, sourceErr := w.absoluteSource(string(v))
			if sourceErr != nil {
				return nil, sourceErr
			}
			tool, err = w.resolveTool(src.label)
		} else {
			tool, err = w.lookupTool(string(v))
		}
		if err == nil && tool == "" {
			return execResult(256, "", "executable not found: "+string(v)), nil
		}
	default:
		return nil, fmt.Errorf("execute requires a tool label, name or which() result")
	}
	if err != nil {
		return nil, err
	}
	var argv []string
	for i := 1; i < arguments.Len(); i++ {
		if p, ok := arguments.Index(i).(repoPath); ok && p.work == w {
			argv = append(argv, p.String())
			continue
		}
		if src, ok := arguments.Index(i).(repoSource); ok {
			if _, err := src.observe(); err != nil {
				return nil, err
			}
			argv = append(argv, src.filename)
			continue
		}
		arg, ok := starlark.AsString(arguments.Index(i))
		if !ok {
			return nil, fmt.Errorf("execute argument %d must be a string", i)
		}
		if err := w.observeCommandPaths(arg); err != nil {
			return nil, err
		}
		argv = append(argv, arg)
	}
	if w.archive != nil {
		if err := w.prepareArchiveCommand(); err != nil {
			return nil, err
		}
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, argv...)
	cmd.Dir = w.root.Name()
	if filepath.IsAbs(dir) && dir != cmd.Dir {
		cmd.Dir, err = w.workingCopy(dir)
		if err != nil {
			return nil, err
		}
	} else if dir != "" && dir != "." && dir != cmd.Dir {
		name, err := w.relativePath(starlark.String(dir))
		if err != nil {
			return nil, err
		}
		if err := w.root.MkdirAll(name, 0755); err != nil {
			return nil, err
		}
		cmd.Dir = filepath.Join(cmd.Dir, name)
	}
	// Paths interpolated before execute() may refer to read-only snapshots.
	// Commands must see later writes and only modify the private tree.
	privatePaths := func(text string) string {
		for snapshot := range w.snapshots {
			text = strings.ReplaceAll(text, snapshot, w.root.Name())
		}
		if filepath.IsAbs(dir) && dir != cmd.Dir {
			text = strings.ReplaceAll(text, dir, cmd.Dir)
		}
		return text
	}
	for i := 1; i < len(cmd.Args); i++ {
		cmd.Args[i] = privatePaths(cmd.Args[i])
	}
	// On Unix Gazelle uses `env -i KEY=value ... tool args...`. Stop
	// rewriting at the command so literal arguments remain untouched.
	if filepath.Base(tool) == "env" {
		for i := 1; i < len(cmd.Args); i++ {
			if cmd.Args[i] == "-i" {
				continue
			}
			if !strings.Contains(cmd.Args[i], "=") {
				break
			}
			cmd.Args[i], err = w.goCacheAssignment(cmd.Args[i])
			if err != nil {
				return nil, err
			}
		}
	}
	cmd.Env = []string{"PATH=" + repositoryToolPath(w.a.graph.RepoEnv)}
	w.inputs.Executed = true
	// go env derives cache defaults from the home directory and GOPATH,
	// even when the caller only asks about GOMODCACHE.
	if filepath.Base(tool) == "go" && len(argv) > 0 && argv[0] == "env" {
		for _, key := range []string{"HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "GOENV", "GOPATH"} {
			w.lookupEnv(key)
		}
	}
	// In addition to declared environ, pass variables explicitly queried
	// by this rule. Keep PATH under repositoryToolPath's control.
	for key := range w.inputs.Env {
		if value, ok := os.LookupEnv(key); ok && key != "PATH" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	for _, key := range w.environ {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	// Overrides belong to this subprocess only. Bazel 9 also accepts
	// None to unset a variable inherited from the repository environment.
	if environment != nil {
		for key, value := range environment.Entries() {
			k, ok := starlark.AsString(key)
			if !ok || k == "" || strings.ContainsAny(k, "=\x00") {
				return nil, fmt.Errorf("execute: invalid environment key %s", key)
			}
			if value == starlark.None && strings.HasPrefix(w.a.bazelVersion, "9.") {
				cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool { return strings.HasPrefix(entry, k+"=") })
				continue
			}
			v, ok := starlark.AsString(value)
			if !ok || strings.ContainsRune(v, 0) {
				return nil, fmt.Errorf("execute: invalid environment value for %s", key)
			}
			if err := w.observeCommandPaths(v); err != nil {
				return nil, err
			}
			assignment, err := w.goCacheAssignment(k + "=" + privatePaths(v))
			if err != nil {
				return nil, err
			}
			cmd.Env = append(cmd.Env, assignment)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if !quiet {
		cmd.Stdout = io.MultiWriter(&stdout, os.Stderr)
		cmd.Stderr = io.MultiWriter(&stderr, os.Stderr)
	}
	if w.a.progress != nil {
		defer w.a.progress.Activity("Running repository tool " + filepath.Base(tool))()
	}
	if err := cmd.Run(); err != nil && (cmd.ProcessState == nil || !cmd.ProcessState.Exited()) {
		return nil, err
	}
	return execResult(cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()), nil
}

func execResult(code int, stdout, stderr string) starlark.Value {
	return record("exec_result", starlark.StringDict{
		"return_code": starlark.MakeInt(code),
		"stdout":      starlark.String(stdout), "stderr": starlark.String(stderr),
	})
}

// Capture small generated repositories with the analysis graph, including
// executable bits. A remote hit can reconstruct them without rerunning tools.
type repoFile struct {
	Data      []byte
	packed    *packedText     // graph hit: inflate only when staging an action input
	Blob      string          `json:",omitempty"` // large archive command output, by SHA-256
	Exec      os.FileMode     `json:",omitempty"`
	Download  *downloadedFile `json:",omitempty"`
	Link      string          `json:",omitempty"`
	Metadata  *metadataFile   `json:",omitempty"`
	Directory bool            `json:",omitempty"`
}

// The graph records the metadata identity, not the downloaded manifest.
type metadataFile struct{ URL, Digest string }

func (w *repoWork) referenceMetadata(files map[string]repoFile) {
	for name, ref := range w.metadata {
		if file, ok := files[name]; ok && cache.Digest(file.Data) == ref.Digest {
			file.Metadata, file.Data = &ref, nil
			files[name] = file
		}
	}
}

func (file repoFile) contents(c repositoryCache) ([]byte, error) {
	if file.packed != nil {
		return file.packed.unpack()
	}
	if ref := file.Metadata; ref != nil {
		data, err := c.localMetadata(ref.URL)
		if err != nil || cache.Digest(data) != ref.Digest {
			return nil, fmt.Errorf("missing or changed repository metadata: %s", ref.URL)
		}
		return data, nil
	}
	return file.Data, nil
}

func (w *repoWork) finish() (*repository, error) {
	if p := w.probe; p != nil && p.exposed {
		if err := p.publishBase(w.a.repositoryCache); err != nil {
			return nil, err
		}
		w.probe = nil
	}
	if w.commandTree != nil {
		return w.finishArchiveCommand()
	}
	if w.archive != nil {
		w.referenceMetadata(w.archive.Files)
		repo := &repository{Archive: w.archive}
		if w.walk != nil {
			defer w.closeWalk()
			if repo.archiveReady(w.a.store.Dir) {
				return repo, nil
			}
			for name, file := range w.archive.Files {
				if file.Link != "" {
					if info, err := w.walk.Stat(name); err != nil || !info.Mode().IsRegular() {
						return nil, fmt.Errorf("invalid repository link %q -> %q", name, file.Link)
					}
				}
			}
			return repo, repo.publish(w.walk.Name())
		}
		if p := w.probe; p != nil && p.temp != "" {
			defer p.discard()
			if repo.archiveReady(w.a.store.Dir) {
				return repo, nil
			}
			if err := w.archive.applyChanges(p.temp, w.a.repositoryCache); err != nil {
				return nil, err
			}
			return repo, repo.publish(p.temp)
		}
		return repo, repo.materializeArchive(w.a.repositoryCache)
	}
	if w.files != nil {
		if len(w.metadata) != 0 || len(w.downloads) != 0 {
			w.referenceMetadata(w.files)
			repo := &repository{Generated: w.files}
			return repo, repo.materializeGenerated(w.a.repositoryCache)
		}
		return &repository{Generated: w.files}, nil
	}
	if w.root == nil {
		return nil, fmt.Errorf("repository rule created no files")
	}
	repo := &repository{Generated: map[string]repoFile{}}
	err := fs.WalkDir(w.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := w.root.Readlink(name)
			if err != nil {
				return err
			}
			repo.Generated[name] = repoFile{Link: link}
			return nil
		}
		if !info.Mode().IsRegular() || !validRepoFile(name) {
			return fmt.Errorf("unsupported repository entry %s", name)
		}
		file := repoFile{Exec: info.Mode() & 0111}
		// The rule may have patched or replaced the download. Only omit
		// the original bytes when the final content still matches.
		if pin := w.downloads[name]; pin != nil {
			digest, err := streamDigest(path.Join(w.root.Name(), name), nil)
			if err != nil {
				return err
			}
			if digest == pin.SHA256 {
				file.Download = pin
				repo.Generated[name] = file
				return nil
			}
		}
		file.Data, err = w.root.ReadFile(name)
		if err != nil {
			return err
		}
		repo.Generated[name] = file
		return nil
	})
	if err != nil {
		return nil, err
	}
	w.referenceMetadata(repo.Generated)
	return repo, repo.materializeGenerated(w.a.repositoryCache)
}

func (r *repository) materializeGenerated(c repositoryCache) error {
	base := path.Join(c.store.Dir, "repositories")
	manifest := generatedManifest(r.Generated)
	r.localRoot = path.Join(base, cache.Key("generated-repo", manifest))
	info, err := os.Stat(r.localRoot)
	published := err == nil && info.IsDir()
	if err := r.prepareGenerated(cache.Store{Dir: c.store.Dir}, manifest, published); err != nil || published {
		return err
	}
	if err := os.MkdirAll(base, 0755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(base, ".generate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := r.writeGenerated(temp, "", c); err != nil {
		return err
	}
	return r.publish(temp)
}

func (file repoFile) stageDownload(dest string, mode os.FileMode, c repositoryCache) error {
	src, err := c.downloadPath(file.Download)
	if err != nil {
		return err
	}
	in := artifact{mode: mode, digest: file.Download.SHA256}
	return in.stageVerified(src, dest, "")
}

func (r *repository) writeGenerated(dir, prefix string, c repositoryCache) error {
	links := map[string]string{}
	for name, file := range r.Generated {
		name, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		if !validRepoFile(name) {
			return fmt.Errorf("invalid generated repository path %q", name)
		}
		if file.Link != "" {
			links[name] = file.Link
			continue
		}
		dest := path.Join(dir, name)
		if err := os.MkdirAll(path.Dir(dest), 0755); err != nil {
			return err
		}
		mode := 0444 | file.Exec&0111
		if file.Download != nil {
			if err := file.stageDownload(dest, mode, c); err != nil {
				return err
			}
		} else {
			data, err := file.contents(c)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dest, data, mode); err != nil {
				return err
			}
		}
	}
	if len(links) != 0 {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		return restoreRepoLinks(root, links)
	}
	return nil
}

package build

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"fazel/internal/cache"
)

// A multi-output action is one cache entry: a truncated result can never
// supply some of the outputs while the others come from a different run.
func encodeOutputs(data [][]byte) []byte {
	if len(data) == 1 {
		return data[0]
	}
	var buf []byte
	for _, file := range data {
		buf = binary.AppendUvarint(buf, uint64(len(file)))
		buf = append(buf, file...)
	}
	return buf
}

func decodeOutputs(buf []byte, n int) [][]byte {
	if n == 1 {
		return [][]byte{buf}
	}
	files := make([][]byte, n)
	for i := range files {
		size, k := binary.Uvarint(buf)
		if k <= 0 || size > uint64(len(buf)-k) {
			return nil
		}
		files[i] = buf[k:][:size]
		buf = buf[k:][size:]
	}
	if len(buf) > 0 {
		return nil
	}
	return files
}

func (o Options) shell() string {
	if o.ShellExecutable != "" {
		return o.ShellExecutable
	}
	return "bash"
}

func (e *executor) prepareExecution(g *graph, opts Options) error {
	tools := os.Getenv("FAZEL_TOOL_PATH")
	if tools != "" {
		e.platform = cache.Key("platform", []any{runtime.GOOS, runtime.GOARCH, tools, e.local})
		if len(g.CCTools) != 0 {
			// Keep compiler and archiver identities separate. An ar update
			// must not invalidate compilation or unrelated generators.
			e.ccPlatforms = make(map[string]string, 2*len(g.CCTools))
			for name, path := range g.CCTools {
				key := cache.Key("cc-platform", []string{e.platform, g.RepoWhich[name]})
				e.ccPlatforms[name], e.ccPlatforms[path] = key, key
				e.tools.Store(name, path)
			}
		}
	} else {
		tools = os.Getenv("PATH")
	}
	e.pathEnv = "PATH=" + tools
	e.shell = opts.shell()
	if opts.ShellExecutable != "" {
		// A wrapper can change in place without invalidating analysis. Only
		// shell actions depend on its contents.
		info, err := os.Stat(e.shell)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
			return fmt.Errorf("--shell_executable: %s is not executable", e.shell)
		}
		digest, err := fileDigest(e.shell, info, e.store.Dir)
		if err != nil {
			return err
		}
		e.shellKey = cache.Key("shell-platform", []string{e.platform, e.shell, digest})
	}
	_, err := os.Stat(e.outputPath(e.binPrefix))
	e.existing = err == nil
	return nil
}

func (e *executor) executable(tool string) (string, error) {
	if strings.Contains(tool, "/") {
		return tool, nil
	}
	if path, ok := e.tools.Load(tool); ok {
		return path.(string), nil
	}
	for _, dir := range filepath.SplitList(strings.TrimPrefix(e.pathEnv, "PATH=")) {
		p := filepath.Join(dir, tool)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			e.tools.Store(tool, p)
			return p, nil
		}
	}
	return "", fmt.Errorf("tool %s not in action PATH", tool)
}

func (e *executor) execute(ctx context.Context, a *action, stageJobs int) (bool, error) {
	if a.Text != nil && a.Text.Manifest != nil {
		// The graph carries only logical paths. Once all producers are
		// published, key the local write by the actual checkout-specific
		// text without copying the entire runfiles closure into a sandbox.
		text, err := e.manifestText(a.Text.Manifest)
		if err != nil {
			return false, err
		}
		a = &action{Outputs: a.Outputs, Text: &textAction{Content: text}, NoRemote: true}
	}
	if a.Link == executableLink && e.files[a.Inputs[0]].mode&0111 == 0 {
		return false, fmt.Errorf("symlink target %s is not executable", a.Inputs[0])
	}
	if a.Link == shellLink && e.files[a.Inputs[0]].mode&0111 == 0 {
		// Preserve the executable-copy fallback for non-executable scripts.
		a.Link = 0
		a.Args = []string{"cp", a.Inputs[0], a.Outputs[0]}
	}
	var key, manifest string
	store := e.store
	if a.NoRemote {
		store.Remote = ""
	}
	if e.platform != "" && !a.NoCache {
		platform := e.platform
		if e.shellKey != "" && (a.Command != "" || a.Script != "" || len(a.Args) != 0 && a.Args[0] == e.shell) {
			platform = e.shellKey
		} else if len(a.Args) != 0 && e.ccPlatforms != nil {
			if key := e.ccPlatforms[a.Args[0]]; key != "" {
				platform = key
			}
		}
		if text := a.Text; text != nil && len(a.Inputs) == 0 && (text.Packed != nil || len(text.Content) >= largeLiteral) {
			// Literal writes have no tools or input files. Hash the payload
			// directly instead of embedding a second JSON copy in the key.
			var digest string
			if text.Packed != nil {
				digest = text.Packed.Digest
			} else {
				digest = cache.Digest([]byte(text.Content))
			}
			key = cache.Key("write", []any{e.platform, a.Outputs, digest})
		} else if a.Depfile != "" {
			manifest = cache.Key("includes", []any{platform, a, a.headers.digest, e.files[a.Inputs[0]].digest})
			if mask, ok := store.Get(manifest); ok && len(mask) == 1+len(a.headers.names) && mask[0] == 1 {
				key = e.dependencyKey(manifest, a, mask)
			}
		} else if a.Run != nil && a.Run.UnusedInputs != nil {
			manifest = cache.Key("unused-inputs", []any{platform, a})
			if mask, ok := store.Get(manifest); ok && len(mask) == len(a.Inputs) {
				key = e.dependencyKey(manifest, a, mask)
			}
		} else {
			parts := make([]any, 0, 2+2*len(a.Inputs))
			parts = append(parts, platform, a)
			for _, name := range a.Inputs {
				in := e.files[name]
				parts = append(parts, in.digest, in.mode)
			}
			kind := "action"
			if a.Command != "" {
				kind = "genrule-strict"
			}
			key = cache.Key(kind, parts)
		}
	}
	if a.Link != 0 || a.LinkTarget != "" {
		return e.publishLink(a, key, store)
	}
	var dest *cache.Output
	if key != "" {
		var group string
		if e.local && e.existing && len(a.Outputs) > 1 && len(a.Trees) == 0 && len(e.files[a.Outputs[0]].producer.children) != 0 {
			var ids []string
			group, ids = e.outputGroupStamp(key, a.Outputs)
			if group != "" && e.reuseOutputs(group, a.Outputs, ids) {
				return true, nil
			}
		}
		if e.local && !a.Directory && len(a.Outputs) == 1 {
			name := a.Outputs[0]
			out := e.files[name]
			dest = &cache.Output{Path: e.outputPath(name), Mode: out.mode, Memo: &e.outputMemo}
			if len(out.producer.children) != 0 {
				dest.Digest = &out.digest
			}
		}
		if a.Directory {
			tree := pendingTree{name: a.Outputs[0]}
			defer tree.discard()
			if ok, err := e.restoreTree(&tree, key, store); err != nil {
				return false, err
			} else if ok {
				return true, e.commitTree(&tree)
			}
		} else if data, ok := store.GetOutput(key, dest); ok {
			if data == nil {
				if dest != nil {
					e.files[a.Outputs[0]].restoreKey = dest.Identity
				}
				return true, nil // streamed directly to the output path
			}
			if files := decodeOutputs(data, len(a.Outputs)); files != nil {
				if len(a.Trees) == 0 {
					if err := e.publish(a, files, ""); err != nil {
						return false, err
					}
					if group != "" {
						e.rememberOutputs(group, key, a.Outputs)
					}
					return true, nil
				}
				if hit, err := e.restoreMixed(a, files, key, store); hit || err != nil {
					return hit, err
				}
			}
		}
		if dest != nil && dest.Digest != nil {
			// Verification can fail after hashing a partial or corrupt record.
			*dest.Digest = ""
		}
	}
	if e.progress != nil {
		if message := e.messages[a.Outputs[0]]; message != "" {
			defer e.progress.Activity(message)()
		}
	}
	if a.Text != nil && a.Text.Packed != nil {
		content, err := a.Text.Packed.unpack()
		if err != nil {
			return false, err
		}
		a.Text.Content = string(content)
	}
	// A terminal write needs neither a shell nor a private execution tree.
	if a.Text != nil && len(a.Inputs) == 0 && len(e.files[a.Outputs[0]].producer.children) == 0 {
		data := []byte(a.Text.Content)
		if key != "" {
			store.Put(key, data)
		}
		return false, e.publish(a, [][]byte{data}, "")
	}
	var dir string
	if e.local {
		var err error
		dir, err = e.openRoot()
		if err != nil {
			return false, err
		}
	} else {
		var err error
		dir, err = os.MkdirTemp("", "fazel-action-*")
		if err != nil {
			return false, err
		}
		defer os.RemoveAll(dir)
		dir, err = e.executionDir(dir)
		if err != nil {
			return false, err
		}
	}
	if err := e.stageInputs(dir, a.Inputs, stageJobs); err != nil {
		return false, err
	}
	if a.headers != nil {
		if err := e.stageInputs(dir, a.headers.names, stageJobs); err != nil {
			return false, err
		}
		if err := e.stageVirtualHeaders(dir, a.headers.virtual); err != nil {
			return false, err
		}
	}
	for _, name := range a.Outputs {
		parent := filepath.Join(dir, name)
		if !a.isTree(name) {
			parent = filepath.Dir(parent)
		}
		if err := os.MkdirAll(parent, 0755); err != nil {
			return false, err
		}
	}
	if err := e.runAction(ctx, a, dir); err != nil {
		return false, err
	}
	if manifest != "" {
		mask, err := a.dependencies(dir)
		if err != nil {
			return false, err
		}
		key = e.dependencyKey(manifest, a, mask)
		store.Put(manifest, mask)
	}
	if a.Directory {
		tree := pendingTree{name: a.Outputs[0]}
		defer tree.discard()
		if err := e.captureTree(filepath.Join(dir, tree.name), &tree, key, store); err != nil {
			return false, err
		}
		return false, e.commitTree(&tree)
	}
	files := make([][]byte, len(a.Outputs))
	trees := make(treeBatch, len(a.Trees))
	if len(trees) != 0 {
		defer trees.discard()
	}
	next := 0
	for i, name := range a.Outputs {
		p := filepath.Join(dir, name)
		if next < len(trees) && a.Trees[next] == name {
			trees[next].name = name
			if err := e.captureTree(p, &trees[next], treeOutputKey(key, name), store); err != nil {
				return false, err
			}
			next++
			files[i] = []byte(e.files[name].digest)
			continue
		}
		info, err := os.Lstat(p)
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("expected regular file %s", name)
		}
		if err := os.Chmod(p, 0555); err != nil {
			return false, err
		}
		if key != "" && e.local && len(a.Outputs) == 1 && info.Size() >= cache.StreamThreshold {
			out := e.files[name]
			var digest *string
			if len(out.producer.children) != 0 {
				digest = &out.digest
			}
			// The shared execution tree already contains the result. On a
			// cache write error, fall back to the normal publication path.
			if err := store.PutFile(key, p, digest); err == nil {
				return false, cache.PublishFile(p, e.outputPath(name), out.mode)
			}
		}
		files[i], err = os.ReadFile(p)
		if err != nil {
			return false, err
		}
	}
	if key != "" {
		store.Put(key, encodeOutputs(files))
	}
	return false, e.publishMixed(a, files, trees, dir)
}

type linkKind uint8

const (
	shellLink linkKind = iota + 1
	fileLink
	executableLink
)

// Cache only the logical target. Absolute symlink paths belong to the
// checkout doing the restore, including links to generated files.
func (e *executor) publishLink(a *action, key string, store cache.Store) (bool, error) {
	name, src, target := a.Outputs[0], a.LinkTarget, a.LinkTarget
	out := e.files[name]
	if target != "" {
		out.digest, out.mode = cache.Digest([]byte(target)), os.ModeSymlink|0777
	} else {
		src = a.Inputs[0]
		in := e.files[src]
		out.digest, out.mode = in.digest, in.mode
		target = e.repos.sourcePath(src)
		if in.producer != nil || isStatusFile(src) {
			target = e.outputPath(src)
		}
		var err error
		target, err = filepath.Abs(target)
		if err != nil {
			return false, err
		}
	}
	hit := false
	if key != "" {
		data, ok := store.Get(key)
		hit = ok && string(data) == src
		if !hit {
			store.Put(key, []byte(src))
		}
	}
	if !hit && e.progress != nil {
		if message := e.messages[name]; message != "" {
			defer e.progress.Activity(message)()
		}
	}
	dest := e.outputPath(name)
	return hit, publishSymlink(target, dest)
}

func publishSymlink(target, dest string) error {
	if previous, err := os.Readlink(dest); err == nil && previous == target {
		return nil
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.Symlink(target, dest); !os.IsExist(err) {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".fazel-link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	return os.Rename(link, dest)
}

func (e *executor) stageInputs(dir string, names []string, jobs int) error {
	if e.local && jobs > 1 && len(names) >= 128 {
		return parallelInputs(len(names), jobs, func(i int) error {
			return e.stageInput(dir, names[i], nil)
		})
	}
	var seen map[string]bool
	if !e.local {
		seen = make(map[string]bool, len(names))
	}
	for _, name := range names {
		if err := e.stageInput(dir, name, seen); err != nil {
			return err
		}
	}
	return nil
}

func (e *executor) stageInput(dir, name string, seen map[string]bool) error {
	in := e.files[name]
	link := in.producer != nil && (in.producer.a.Link != 0 || in.producer.a.LinkTarget != "")
	// A compiler may stage a virtual link while its standalone symlink
	// action is still publishing. Only regular outputs need its hit state.
	if e.local && in.producer != nil && !link && !in.producer.hit {
		return nil // the prerequisite already wrote its output in this tree
	}
	write := func() error {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return err
		}
		e.staged.Add(1)
		if name == javaBin && e.repos[javaRuntime] != nil {
			// The launcher resolves libjli and the JVM relative to its real path.
			return os.Symlink(e.repos.sourcePath(name), p)
		}
		if link {
			if target := in.producer.a.LinkTarget; target != "" {
				return os.Symlink(target, p)
			}
			src := in.producer.a.Inputs[0]
			if err := e.stageInput(dir, src, seen); err != nil {
				return err
			}
			target, err := filepath.Abs(filepath.Join(dir, src))
			if err != nil {
				return err
			}
			return os.Symlink(target, p)
		}
		if in.producer != nil && in.mode.IsDir() {
			if err := os.Mkdir(p, 0755); err != nil {
				return err
			}
			unpack := func(src io.Reader) error {
				return e.unpackTree(name, p, src, func(target string) error {
					return e.stageInput(dir, target, seen)
				})
			}
			if in.restoreKey != "" {
				// A cached SDK can be hundreds of MiB. Try a private snapshot
				// before streaming the record. Never mix partial clones with
				// the fallback, including trees that contain relative links.
				if digest := e.verifiedTree(name, in.restoreKey, p); digest != "" && digest == in.digest {
					return nil
				}
				if err := os.RemoveAll(p); err != nil {
					return err
				}
				if err := os.Mkdir(p, 0755); err != nil {
					return err
				}
				var digest string
				dest := cache.Output{Digest: &digest, Unpack: unpack}
				data, ok := (cache.Store{Dir: e.store.Dir}).GetOutput(in.restoreKey, &dest)
				if !ok || digest != in.digest {
					return fmt.Errorf("%s changed during the build", name)
				}
				if data == nil {
					return nil
				}
				return unpack(bytes.NewReader(data))
			}
			return unpack(bytes.NewReader(in.data))
		}
		if e.local && in.producer != nil {
			return in.stageVerified(e.outputPath(name), p, "")
		}
		if in.producer == nil && in.data == nil {
			return e.stageSource(in, name, p)
		}
		return os.WriteFile(p, in.data, in.mode)
	}
	if !e.local {
		if seen[name] {
			return nil
		}
		seen[name] = true
		return write()
	}
	in.stage.Do(func() {
		in.stageErr = write()
		in.data = nil // all other consumers use this staged copy
	})
	return in.stageErr
}

const genruleSetup = "external/bazel_tools/tools/genrule/genrule-setup.sh"

type runfilesKey string

// Only cache misses need a runfiles tree. Shared workers launching the
// same tool must wait for its entire tree before entering the executable.
func (e *executor) stageTool(dir, program, workspace string, files runfileManifest) error {
	create := func() error {
		base, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		return e.linkRunfiles(filepath.Join(base, program+".runfiles"), workspace, files,
			func(file string, _ bool) string { return filepath.Join(base, file) })
	}
	if !e.local {
		return create()
	}
	once, _ := e.tools.LoadOrStore(runfilesKey(program), sync.OnceValue(create))
	return once.(func() error)()
}

func (e *executor) runAction(ctx context.Context, a *action, dir string) error {
	if text := a.Text; text != nil {
		content := text.Content
		if text.Args != nil {
			values, err := text.Args.expand(dir, make(map[string][]string))
			if err != nil {
				return err
			}
			content = paramContent(values, text.Args.Format)
		} else if len(a.Inputs) > 0 {
			data, err := os.ReadFile(filepath.Join(dir, a.Inputs[0]))
			if err != nil {
				return err
			}
			content = string(data)
			for _, pair := range text.Substitutions {
				content = strings.ReplaceAll(content, pair[0], pair[1])
			}
		}
		return os.WriteFile(filepath.Join(dir, a.Outputs[0]), []byte(content), 0555)
	}
	args := a.Args
	if a.Run != nil && len(a.Run.Deferred) != 0 {
		var err error
		args, err = e.expandArgs(a, dir)
		if err != nil {
			return err
		}
	} else if a.Script != "" {
		// Long genrules source the setup file by exec path. Publish it
		// atomically since several scripts can share this execution tree.
		if err := cache.WriteFile(filepath.Join(dir, genruleSetup), []byte("set -eu -o pipefail\n"), 0444); err != nil {
			return err
		}
		args = []string{e.shell, a.Script}
	} else if len(args) == 0 {
		args = []string{e.shell, "-eu", "-o", "pipefail", "-c", a.Command}
	}
	tool, err := e.executable(args[0])
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, tool, args[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{e.pathEnv, "LC_ALL=C"}
	if a.Run != nil {
		for program, files := range a.Run.Runfiles {
			if err := e.stageTool(dir, program, a.Run.Workspace, files); err != nil {
				return err
			}
		}
		if a.Command == "" && a.Script == "" {
			// run and run_shell default to an empty environment.
			cmd.Env = []string{}
			if a.Run.DefaultEnv {
				cmd.Env = append(cmd.Env, e.pathEnv)
			}
			cmd.Env = append(cmd.Env, a.Run.Env...)
		}
	} else if args[0] == "gcc" {
		// GCC embeds PWD in DWARF. Keep debug objects location independent.
		cmd.Env = append(cmd.Env, "PWD=/proc/self/cwd")
	}
	log, err := cmd.CombinedOutput()
	// On Linux a concurrent fork can briefly retain a writable staging
	// descriptor until exec closes it. Retry only a refused exec, never an
	// action that started (it may already have produced side effects).
	for delay := time.Millisecond; cmd.Process == nil && errors.Is(err, syscall.ETXTBSY) && delay <= 32*time.Millisecond; delay *= 2 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		retry := exec.CommandContext(ctx, tool, args[1:]...)
		retry.Dir, retry.Env = dir, cmd.Env
		cmd = retry
		log, err = cmd.CombinedOutput()
	}
	if err != nil {
		if a.Run != nil && cmd.ProcessState != nil {
			log = a.appendCapturedLog(dir, log)
		}
		return fmt.Errorf("%w: %s", err, log)
	}
	return nil
}

// rules_ts runs isolated type checks through the rules_js launcher, which
// redirects diagnostics into a declared marker file. A failed action never
// publishes that file, so include its text before discarding the tree.
func (a *action) appendCapturedLog(dir string, log []byte) []byte {
	var bin string
	for _, entry := range a.Run.Env {
		if value, ok := strings.CutPrefix(entry, "BAZEL_BINDIR="); ok {
			bin = value
		}
	}
	for _, entry := range a.Run.Env {
		key, name, _ := strings.Cut(entry, "=")
		if key != "JS_BINARY__STDOUT_OUTPUT_FILE" && key != "JS_BINARY__STDERR_OUTPUT_FILE" {
			continue
		}
		if !strings.HasPrefix(name, "bazel-out/") {
			name = filepath.Join(bin, name)
		}
		if !slices.Contains(a.Outputs, name) {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		text, err := io.ReadAll(io.LimitReader(f, 64<<10))
		f.Close()
		if err == nil && !bytes.ContainsRune(text, 0) {
			if len(log) != 0 && log[len(log)-1] != '\n' {
				log = append(log, '\n')
			}
			log = append(log, text...)
		}
	}
	return log
}

// Go compilation produces an archive, export data and an imports list in a
// single record. Reuse the whole group only if the record and every output
// have the same local identities as on both sides of a verified restore.
func (e *executor) outputGroupStamp(key string, names []string) (string, []string) {
	record, err := e.store.RecordInfo(key)
	if err != nil || !record.Mode().IsRegular() || record.Size() < 64<<10 {
		return "", nil
	}
	ids := make([]string, len(names)+1)
	ids[0] = cache.FileIdentity(key, record)
	if ids[0] == "" {
		return "", nil
	}
	for i, name := range names {
		dest := e.outputPath(name)
		info, err := os.Lstat(dest)
		if err != nil || info.Mode() != e.files[name].mode {
			return "", nil
		}
		ids[i+1] = cache.FileIdentity(dest, info)
	}
	return cache.Key("published-group", ids), ids[1:]
}

func (e *executor) reuseOutputs(stamp string, names, ids []string) bool {
	digests := e.outputMemo.Lookup(e.store.Dir, stamp, len(names))
	if digests == "" {
		return false
	}
	for i, name := range names {
		out := e.files[name]
		out.digest, digests = digests[:64], digests[64:]
		out.restoreKey = ids[i]
	}
	return true
}

func (e *executor) rememberOutputs(stamp, key string, names []string) {
	after, ids := e.outputGroupStamp(key, names)
	if after != stamp {
		return
	}
	var digests strings.Builder
	digests.Grow(64 * len(names))
	for i, name := range names {
		out := e.files[name]
		out.restoreKey = ids[i]
		digests.WriteString(out.digest)
	}
	e.outputMemo.Remember(stamp, digests.String())
}

func (e *executor) publish(a *action, files [][]byte, dir string) error {
	for i, name := range a.Outputs {
		out := e.files[name]
		if out.mode.IsDir() {
			continue // the corresponding record slot is a tree digest
		}
		data := files[i]
		// Only downstream actions need an input digest. Local misses already
		// have the file in the execution tree and never need the bytes again.
		if len(out.producer.children) > 0 {
			if out.digest == "" {
				out.digest = cache.Digest(data)
			}
			if !e.local {
				out.data = data
			}
		}
		dest := e.outputPath(name)
		if e.existing && dir == "" && matchesOutput(dest, data, out.mode) {
			continue
		}
		// A fresh checkout on the same filesystem needs no second data copy.
		// For existing destinations preserve atomic replacement via rename.
		if dir != "" {
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			if os.Link(filepath.Join(dir, name), dest) == nil {
				continue
			}
		}
		if err := cache.WriteFile(dest, data, out.mode); err != nil {
			return err
		}
	}
	return nil
}

// Never trust timestamps or follow symlinks when deciding to skip a write.
func matchesOutput(path string, data []byte, mode os.FileMode) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != mode || info.Size() != int64(len(data)) {
		return false
	}
	previous, err := os.ReadFile(path)
	return err == nil && bytes.Equal(previous, data)
}

package build

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"go.starlark.net/syntax"
)

type runfileManifest struct {
	Files       []string
	Roots       map[string]string `json:",omitempty"`
	PythonInits bool              `json:",omitempty"`
	NoLegacy    bool              `json:",omitempty"`
	// Analysis needs every producer, including files shadowed at the same
	// runfiles path. Execution only needs the final symlink destinations.
	shadowed []string
}

func (m runfileManifest) inputs() []string {
	if len(m.Roots) == 0 && len(m.shadowed) == 0 {
		return m.Files
	}
	return slices.Concat(m.Files, m.shadowed, slices.Sorted(maps.Values(m.Roots)))
}

// FilesToRunProvider exposes the MANIFEST link, not the sibling file
// containing the list. Defer both until a consumer asks for their bytes.
func (a *analyzer) runfilesManifest(owner label, workspace string, r *dependencyRuntime, mapping *ruleFile) (*ruleFile, error) {
	name := r.program + ".runfiles/MANIFEST"
	if out := a.manifests[name]; out != nil {
		return out, nil
	}
	m := r.manifest
	paths := make(map[string]string, len(m.Files)+len(m.Roots)+2)
	add := func(rel, file string) {
		if repo, tail := splitRepository(rel); repo != "" {
			paths[repo+"/"+tail] = file
			if m.NoLegacy || strings.HasPrefix(a.bazelVersion, "9.") {
				return
			}
		}
		paths[workspace+"/"+rel] = file
	}
	if m.PythonInits {
		for _, rel := range pythonInitFiles(m.Files) {
			add(rel, "")
		}
	}
	for _, file := range m.Files {
		rel, _ := relativeFile(file, r.bin)
		add(rel, file)
	}
	rel, _ := relativeFile(r.program, r.bin)
	add(rel, r.program)
	maps.Copy(paths, m.Roots)
	if mapping != nil {
		paths["_repo_mapping"] = mapping.name
	}
	inputs := slices.Sorted(maps.Values(paths))
	inputs = slices.DeleteFunc(slices.Compact(inputs), func(name string) bool { return name == "" })
	source := r.program + ".runfiles_manifest"
	if err := a.deferAction(action{Inputs: inputs, Outputs: []string{source}, Text: &textAction{Manifest: paths}}); err != nil {
		return nil, err
	}
	if err := a.deferAction(action{Inputs: []string{source}, Outputs: []string{name}, Link: fileLink}); err != nil {
		return nil, err
	}
	out := r.file(name)
	out.owner = owner
	a.manifests[name] = out
	return out, nil
}

func (e *executor) manifestText(paths map[string]string) (string, error) {
	workspace, err := os.Getwd()
	if err != nil {
		return "", err
	}
	escapeName := strings.NewReplacer("\\", "\\b", " ", "\\s", "\n", "\\n")
	escapeDest := strings.NewReplacer("\\", "\\b", "\n", "\\n")
	var text strings.Builder
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		file := paths[name]
		var dest string
		if file != "" {
			in := e.files[file]
			if in == nil {
				return "", fmt.Errorf("unknown runfile %q", file)
			}
			dest = e.repos.sourcePath(file)
			if in.producer != nil || isStatusFile(file) {
				dest = e.outputPath(file)
			}
			if !filepath.IsAbs(dest) {
				dest = filepath.Join(workspace, dest)
			}
		}
		// Bazel marks escaped records with a leading space. Spaces in
		// the destination are literal since it is the last field.
		if strings.ContainsAny(name, " \n\\") || strings.ContainsAny(dest, "\n\\") {
			text.WriteByte(' ')
			name = escapeName.Replace(name)
			dest = escapeDest.Replace(dest)
		}
		text.WriteString(name)
		text.WriteByte(' ')
		text.WriteString(dest)
		text.WriteByte('\n')
	}
	return text.String(), nil
}

// Bzlmod uses the canonical main repository name. For legacy projects
// read the literal workspace declaration without executing repository rules.
func workspaceName() (string, error) {
	if _, err := os.Stat("MODULE.bazel"); err == nil {
		return "_main", nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	for _, filename := range []string{"WORKSPACE.bazel", "WORKSPACE"} {
		data, err := os.ReadFile(filename)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		f, err := syntax.Parse(filename, data, 0)
		if err != nil {
			return "", err
		}
		for _, stmt := range f.Stmts {
			expr, ok := stmt.(*syntax.ExprStmt)
			if !ok {
				continue
			}
			call, ok := expr.X.(*syntax.CallExpr)
			if !ok {
				continue
			}
			fn, ok := call.Fn.(*syntax.Ident)
			if !ok || fn.Name != "workspace" {
				continue
			}
			for _, arg := range call.Args {
				kw, ok := arg.(*syntax.BinaryExpr)
				if !ok || kw.Op != syntax.EQ {
					continue
				}
				key, ok := kw.X.(*syntax.Ident)
				if !ok || key.Name != "name" {
					continue
				}
				if lit, ok := kw.Y.(*syntax.Literal); ok {
					if name, ok := lit.Value.(string); ok && validPath(name) && !strings.Contains(name, "/") {
						return name, nil
					}
				}
				return "", fmt.Errorf("%s: expected a literal workspace name", filename)
			}
		}
		return "__main__", nil
	}
	return "_main", nil
}

func (a *analyzer) programArgs(pkg, program string, args []string, locations map[label][]string) error {
	if a.opts.Command == "build" {
		return nil
	}
	values, err := a.expandTokens(pkg, args, locations, nil, true)
	if err != nil {
		return err
	}
	if a.graph.ProgramArgs == nil {
		a.graph.ProgramArgs = make(map[string][]string)
	}
	a.graph.ProgramArgs[program] = values
	return nil
}

type programRun struct {
	program      string
	shard, total int
}

func (r programRun) label(path string) string {
	if r.total > 1 {
		return fmt.Sprintf("%s (shard %d of %d)", path, r.shard+1, r.total)
	}
	return path
}

func (g *graph) runPrograms(e *executor, opts Options) error {
	name, err := g.workspace()
	if err != nil {
		return err
	}
	// Expand after deduplicating suite members. All shards and ordinary
	// tests share one job limit and one deterministic log replay order.
	runs := make([]programRun, 0, len(g.Programs))
	for _, program := range g.Programs {
		total := max(1, g.ProgramShards[program])
		for shard := range total {
			runs = append(runs, programRun{program, shard, total})
		}
	}
	run := func(r programRun, stdout, stderr *os.File) error {
		if err := g.runProgram(e, name, r, opts, stdout, stderr); err != nil {
			return fmt.Errorf("%s: %w", r.label(r.program), err)
		}
		return nil
	}
	if len(runs) == 1 {
		if opts.Progress != nil {
			opts.Progress.Running(e.displayPath(runs[0].program))
		}
		return run(runs[0], os.Stdout, os.Stderr)
	}

	// Run independent tests up to the build's job limit. Spool logs to
	// disk so slow tests cannot block workers or retain a suite's output
	// in memory. Replay both streams in target order even on failure.
	if opts.Progress != nil {
		opts.Progress.Phase("Testing", len(runs))
	}
	logs, err := os.MkdirTemp("", "fazel-test-logs-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(logs)
	results := make([]error, len(runs))
	logPath := func(i int, stream string) string {
		return filepath.Join(logs, fmt.Sprintf("%d.%s", i, stream))
	}
	err = parallelInputs(len(runs), opts.Jobs, func(i int) error {
		stdout, err := os.Create(logPath(i, "out"))
		if err != nil {
			return err
		}
		defer stdout.Close()
		stderr, err := os.Create(logPath(i, "err"))
		if err != nil {
			return err
		}
		defer stderr.Close()
		r := runs[i]
		var label string
		if opts.Progress != nil {
			label = r.label(e.displayPath(r.program))
			opts.Progress.Started(label)
		}
		results[i] = run(r, stdout, stderr)
		if opts.Progress != nil {
			status := "Passed"
			if results[i] != nil {
				status = "Failed"
			}
			opts.Progress.Completed(label, status)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if opts.Progress != nil {
		opts.Progress.Flush()
	}
	for i := range results {
		for _, log := range []struct {
			stream string
			dest   *os.File
		}{{"out", os.Stdout}, {"err", os.Stderr}} {
			f, err := os.Open(logPath(i, log.stream))
			if err != nil {
				return err
			}
			_, err = io.Copy(log.dest, f)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	return errors.Join(results...)
}

// Unsandboxed actions can intentionally install executable tools for use
// after the build. Their runfiles must survive cleanup of the execution
// tree, including on fresh workers. Publish only complete link trees.
func (e *executor) publishRunfiles(program, name string, files runfileManifest) error {
	dest := e.outputPath(program) + ".runfiles"
	tmp, err := newTree(dest)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if !slices.Contains(files.Files, program) {
		files.Files = append(slices.Clip(files.Files), program)
	}
	if err := e.checkoutRunfiles(tmp, name, files); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		return err
	}
	return publishTree(tmp, dest)
}

// Keep absolute symlink destinations out of the worktree-independent graph.
func (e *executor) checkoutRunfiles(root, name string, files runfileManifest) error {
	workspace, err := os.Getwd()
	if err != nil {
		return err
	}
	return e.linkRunfiles(root, name, files, func(file string, generated bool) string {
		src := e.repos.sourcePath(file)
		if generated {
			src = e.outputPath(file)
		}
		if !filepath.IsAbs(src) {
			src = filepath.Join(workspace, src)
		}
		return src
	})
}

func (g *graph) runProgram(e *executor, name string, r programRun, opts Options, stdout, stderr *os.File) error {
	program := r.program
	workspace, err := os.Getwd()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "fazel-run-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// Launchers discover their runfiles beside $0 and locate the execroot
	// via the bazel-out component of the runfiles working directory.
	launcher := filepath.Join(dir, program)
	root := launcher + ".runfiles"
	binPrefix := opts.binPrefix()
	if err := e.checkoutRunfiles(root, name, g.Runfiles[program]); err != nil {
		return err
	}
	published := filepath.Join(workspace, e.outputPath(program))
	if err := os.Symlink(published, launcher); err != nil {
		return err
	}
	for _, sibling := range g.RunSiblings {
		if !validTargetName(sibling) || filepath.Base(sibling) != sibling {
			return fmt.Errorf("invalid sibling output %q", sibling)
		}
		if err := os.Symlink(filepath.Join(filepath.Dir(published), sibling), filepath.Join(filepath.Dir(launcher), sibling)); err != nil {
			return err
		}
	}
	cmd := exec.Command(launcher, slices.Concat(g.ProgramArgs[program], opts.Args)...)
	repo := filepath.Join(root, name)
	cmd.Dir = repo
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if opts.Command == "run" {
		cmd.Stdin = os.Stdin
	}
	cmd.Env = os.Environ()
	if opts.Command == "test" {
		// Fazel itself may be running inside a sharded test.
		cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			switch key {
			case "TEST_SHARD_INDEX", "TEST_TOTAL_SHARDS", "TEST_SHARD_STATUS_FILE",
				"GTEST_SHARD_INDEX", "GTEST_TOTAL_SHARDS", "GTEST_SHARD_STATUS_FILE":
				return true
			}
			return false
		})
	}
	cmd.Env = append(cmd.Env, "PWD="+repo, "RUNFILES_DIR="+root, "JAVA_RUNFILES="+root)
	for _, entry := range g.ProgramEnv[program] {
		if strings.Contains(entry, "=") {
			cmd.Env = append(cmd.Env, entry)
		} else if value, ok := os.LookupEnv(entry); ok {
			cmd.Env = append(cmd.Env, entry+"="+value)
		}
	}
	var shardStatus string
	if opts.Command == "test" {
		tmp := filepath.Join(dir, "tmp")
		if err := os.Mkdir(tmp, 0700); err != nil {
			return err
		}
		binary, _ := relativeFile(program, binPrefix)
		cmd.Env = append(cmd.Env, "TEST_SRCDIR="+root, "TEST_WORKSPACE="+name,
			"TEST_TMPDIR="+tmp, "GTEST_TMP_DIR="+tmp, "TEST_BINARY="+binary)
		if r.total > 1 {
			shardStatus = filepath.Join(dir, "test.shard")
			for _, prefix := range []string{"TEST_", "GTEST_"} {
				cmd.Env = append(cmd.Env, prefix+"SHARD_INDEX="+strconv.Itoa(r.shard),
					prefix+"TOTAL_SHARDS="+strconv.Itoa(r.total), prefix+"SHARD_STATUS_FILE="+shardStatus)
			}
		}
	} else {
		cmd.Env = append(cmd.Env, "BUILD_WORKSPACE_DIRECTORY="+workspace, "BUILD_WORKING_DIRECTORY="+workspace)
	}
	err = cmd.Run()
	// Bazel's shell launcher accepts executable text without a shebang.
	// Nix build sandboxes lack both /bin/bash and /usr/bin/env.
	if errors.Is(err, syscall.ENOEXEC) || errors.Is(err, os.ErrNotExist) {
		f, openErr := os.Open(cmd.Path)
		if openErr != nil {
			return err
		}
		var buf [512]byte
		n, _ := f.Read(buf[:])
		f.Close()
		header := string(buf[:n])
		if strings.ContainsRune(header, 0) {
			return err
		}
		shell := os.Getenv("FAZEL_SCRIPT_SHELL")
		if shell == "" {
			shell = "bash"
		}
		if errors.Is(err, os.ErrNotExist) {
			switch {
			case strings.HasPrefix(header, "#!/usr/bin/env python3\n"):
				shell = os.Getenv("FAZEL_PYTHON")
				if shell == "" {
					shell = "python3"
				}
			case strings.HasPrefix(header, "#!/bin/bash\n"), strings.HasPrefix(header, "#!/usr/bin/env bash\n"):
			default:
				return err
			}
		}
		script := exec.Command(shell, cmd.Args...)
		script.Dir, script.Env = cmd.Dir, cmd.Env
		script.Stdin, script.Stdout, script.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
		err = script.Run()
	}
	// A failure before the runner touched the file is more informative
	// than a missing sharding handshake.
	if err == nil && shardStatus != "" {
		_, err = os.Stat(shardStatus)
		if os.IsNotExist(err) {
			return fmt.Errorf("sharding requested, but the test runner did not touch TEST_SHARD_STATUS_FILE")
		}
	}
	return err
}

// Bazel builds the runfiles manifest in depset order. A direct file can
// replace a transitive source at the same short path, e.g. a copy to bin.
func runfilePaths(files []string, binPrefix string) (visible, shadowed []string) {
	positions := make(map[string]int, len(files))
	out := files[:0]
	for _, file := range files {
		rel, _ := relativeFile(file, binPrefix)
		if i, ok := positions[rel]; ok {
			shadowed = append(shadowed, out[i])
			out[i] = file
		} else {
			positions[rel] = len(out)
			out = append(out, file)
		}
	}
	return out, shadowed
}

func (e *executor) linkRunfiles(root, name string, manifest runfileManifest, source func(string, bool) string) error {
	repo := filepath.Join(root, name)
	if err := os.MkdirAll(repo, 0755); err != nil {
		return err
	}
	linked := make(map[string]bool)
	for _, file := range manifest.Files {
		rel, generated := relativeFile(file, e.binPrefix)
		if !validTargetName(rel) {
			return fmt.Errorf("invalid runfile %q", rel)
		}
		dest := filepath.Join(repo, rel)
		if external, tail := splitRepository(rel); external != "" {
			dest = filepath.Join(root, external, tail)
			// Bazel 7 enables legacy_external_runfiles by default. One
			// directory link per repository serves all of its rootpaths.
			if !manifest.NoLegacy && !linked[external] {
				legacy := filepath.Join(repo, "external")
				if err := os.MkdirAll(legacy, 0755); err != nil {
					return err
				}
				if err := os.Symlink(filepath.Join("..", "..", external), filepath.Join(legacy, external)); err != nil {
					return err
				}
				linked[external] = true
			}
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		// An unresolved symlink is itself the artifact. Reproduce its
		// relative target inside runfiles so Node sees the package's
		// real directory and resolves dependencies from its siblings.
		var target string
		if in := e.files[file]; in != nil && in.producer != nil && e.repoLinks[file] == "" {
			target = in.producer.a.LinkTarget
		}
		if target == "" {
			target = source(file, generated)
		}
		if err := os.Symlink(target, dest); err != nil {
			return err
		}
	}
	if len(manifest.Roots) > 0 || manifest.PythonInits {
		// A root entry must never traverse a directory symlink into
		// the workspace or a previously staged repository.
		tree, err := os.OpenRoot(root)
		if err != nil {
			return err
		}
		defer tree.Close()
		if manifest.PythonInits {
			for _, file := range pythonInitFiles(manifest.Files) {
				dest := filepath.Join(name, file)
				if external, tail := splitRepository(file); external != "" {
					dest = filepath.Join(external, tail)
				}
				f, err := tree.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0444)
				if err != nil {
					return err
				}
				if err := f.Close(); err != nil {
					return err
				}
			}
		}
		for dest, file := range manifest.Roots {
			rel, generated := relativeFile(file, e.binPrefix)
			if !validTargetName(dest) || !validTargetName(rel) {
				return fmt.Errorf("invalid root symlink %q -> %q", dest, file)
			}
			if err := tree.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			if err := tree.Symlink(source(file, generated), dest); err != nil {
				return err
			}
		}
	}
	return nil
}

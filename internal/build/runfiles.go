package build

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"go.starlark.net/syntax"
)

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

// Materialize runfiles only when launching a program. Keep absolute
// symlink destinations out of the worktree-independent analysis cache.
func (g *graph) runProgram(program string, opts Options) error {
	name, err := g.workspace()
	if err != nil {
		return err
	}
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
	err = linkRunfiles(root, name, binPrefix, g.Runfiles[program], func(file string, generated bool) string {
		src := g.Repositories.sourcePath(file)
		if generated {
			src = outputPath(file)
		}
		if !filepath.IsAbs(src) {
			src = filepath.Join(workspace, src)
		}
		return src
	})
	if err != nil {
		return err
	}
	if err := os.Symlink(filepath.Join(workspace, outputPath(program)), launcher); err != nil {
		return err
	}
	cmd := exec.Command(launcher, append(g.ProgramArgs[program], opts.Args...)...)
	repo := filepath.Join(root, name)
	cmd.Dir = repo
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "PWD="+repo, "RUNFILES_DIR="+root, "JAVA_RUNFILES="+root)
	if opts.Command == "test" {
		tmp := filepath.Join(dir, "tmp")
		if err := os.Mkdir(tmp, 0700); err != nil {
			return err
		}
		binary, _ := relativeFile(program, binPrefix)
		cmd.Env = append(cmd.Env, "TEST_SRCDIR="+root, "TEST_WORKSPACE="+name,
			"TEST_TMPDIR="+tmp, "TEST_BINARY="+binary)
	} else {
		cmd.Env = append(cmd.Env, "BUILD_WORKSPACE_DIRECTORY="+workspace, "BUILD_WORKING_DIRECTORY="+workspace)
	}
	err = cmd.Run()
	// Bazel's shell launcher accepts executable text without a shebang.
	// Nix build sandboxes also lack the conventional /bin/bash interpreter.
	if errors.Is(err, syscall.ENOEXEC) || errors.Is(err, os.ErrNotExist) {
		f, openErr := os.Open(cmd.Path)
		if openErr != nil {
			return err
		}
		var buf [512]byte
		n, _ := f.Read(buf[:])
		f.Close()
		header := string(buf[:n])
		if strings.ContainsRune(header, 0) || (errors.Is(err, os.ErrNotExist) && !strings.HasPrefix(header, "#!/bin/bash\n")) {
			return err
		}
		shell := os.Getenv("FAZEL_SCRIPT_SHELL")
		if shell == "" {
			shell = "bash"
		}
		script := exec.Command(shell, cmd.Args...)
		script.Dir, script.Env = cmd.Dir, cmd.Env
		script.Stdin, script.Stdout, script.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
		return script.Run()
	}
	return err
}

// Bazel builds the runfiles manifest in depset order. A direct file can
// replace a transitive source at the same short path, e.g. a copy to bin.
func runfilePaths(files []string, binPrefix string) []string {
	positions := make(map[string]int, len(files))
	out := files[:0]
	for _, file := range files {
		rel, _ := relativeFile(file, binPrefix)
		if i, ok := positions[rel]; ok {
			out[i] = file
		} else {
			positions[rel] = len(out)
			out = append(out, file)
		}
	}
	return out
}

func linkRunfiles(root, name, binPrefix string, files []string, source func(string, bool) string) error {
	repo := filepath.Join(root, name)
	if err := os.MkdirAll(repo, 0755); err != nil {
		return err
	}
	linked := make(map[string]bool)
	for _, file := range files {
		rel, generated := relativeFile(file, binPrefix)
		if !validPath(rel) {
			return fmt.Errorf("invalid runfile %q", rel)
		}
		dest := filepath.Join(repo, rel)
		if external, tail := splitRepository(rel); external != "" {
			dest = filepath.Join(root, external, tail)
			// Bazel 7 enables legacy_external_runfiles by default. One
			// directory link per repository serves all of its rootpaths.
			if !linked[external] {
				legacy := filepath.Join(repo, "external")
				if err := os.MkdirAll(legacy, 0755); err != nil {
					return err
				}
				if err := os.Symlink(filepath.Join(root, external), filepath.Join(legacy, external)); err != nil {
					return err
				}
				linked[external] = true
			}
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := os.Symlink(source(file, generated), dest); err != nil {
			return err
		}
	}
	return nil
}

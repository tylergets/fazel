package build

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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

// Materialize runfiles only when launching a program. Keep absolute
// symlink destinations out of the worktree-independent analysis cache.
func runProgram(program string, files []string, opts Options) error {
	name, err := workspaceName()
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
	root := filepath.Join(dir, "runfiles")
	repo := filepath.Join(root, name)
	binPrefix := opts.binPrefix()
	for _, file := range files {
		rel, generated := strings.CutPrefix(file, binPrefix)
		if !validPath(rel) {
			return fmt.Errorf("invalid runfile %q", rel)
		}
		src := file
		if generated {
			src = outputPath(file)
		}
		dest := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join(workspace, src), dest); err != nil {
			return err
		}
	}
	cmd := exec.Command(filepath.Join(workspace, outputPath(program)), opts.Args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "RUNFILES_DIR="+root, "JAVA_RUNFILES="+root)
	if opts.Command == "test" {
		tmp := filepath.Join(dir, "tmp")
		if err := os.Mkdir(tmp, 0700); err != nil {
			return err
		}
		cmd.Dir = repo
		cmd.Env = append(cmd.Env, "PWD="+repo, "TEST_SRCDIR="+root, "TEST_WORKSPACE="+name,
			"TEST_TMPDIR="+tmp, "TEST_BINARY="+strings.TrimPrefix(program, binPrefix))
	} else {
		cmd.Env = append(cmd.Env, "BUILD_WORKSPACE_DIRECTORY="+workspace, "BUILD_WORKING_DIRECTORY="+workspace)
	}
	return cmd.Run()
}

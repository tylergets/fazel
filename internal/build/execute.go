package build

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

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

func (e *executor) execute(ctx context.Context, a *action) (bool, error) {
	tools := os.Getenv("FAZEL_TOOL_PATH")
	var key, manifest string
	if tools != "" {
		if a.Depfile != "" {
			manifest = cache.Key("includes", []any{runtime.GOOS, runtime.GOARCH, tools, e.local, a, e.files[a.Inputs[0]].digest})
			if mask, ok := e.store.Get(manifest); ok && len(mask) == len(a.Inputs) && mask[0] == 1 {
				key = e.objectKey(manifest, a.Inputs, mask)
			}
		} else {
			parts := []any{runtime.GOOS, runtime.GOARCH, tools, e.local, a}
			for _, name := range a.Inputs {
				in := e.files[name]
				parts = append(parts, in.digest, in.mode)
			}
			key = cache.Key("action", parts)
		}
	} else {
		tools = os.Getenv("PATH")
	}
	if key != "" {
		if data, ok := e.store.Get(key); ok {
			if files := decodeOutputs(data, len(a.Outputs)); files != nil {
				return true, e.publish(a, files, "")
			}
		}
	}
	var dir string
	if e.local {
		root, err := e.openRoot()
		if err != nil {
			return false, err
		}
		dir = root.Name()
	} else {
		var err error
		dir, err = os.MkdirTemp("", "fazel-action-*")
		if err != nil {
			return false, err
		}
		defer os.RemoveAll(dir)
	}
	for _, name := range a.Inputs {
		in := e.files[name]
		if e.local && in.producer != nil && !in.producer.hit {
			continue // the prerequisite already wrote its output in this tree
		}
		write := func() error {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				return err
			}
			e.staged.Add(1)
			return os.WriteFile(p, in.data, in.mode)
		}
		if e.local {
			in.stage.Do(func() { in.stageErr = write() })
			if in.stageErr != nil {
				return false, in.stageErr
			}
		} else if err := write(); err != nil {
			return false, err
		}
	}
	for _, name := range a.Outputs {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
			return false, err
		}
	}
	args := a.Args
	if len(args) == 0 {
		args = []string{"bash", "-e", "-o", "pipefail", "-c", a.Command}
	}
	tool := args[0]
	if !strings.Contains(tool, "/") {
		for _, path := range filepath.SplitList(tools) {
			p := filepath.Join(path, tool)
			if info, err := os.Stat(p); err == nil && info.Mode()&0111 != 0 {
				tool = p
				break
			}
		}
		if !strings.Contains(tool, "/") {
			return false, fmt.Errorf("tool %s not in action PATH", tool)
		}
	}
	cmd := exec.CommandContext(ctx, tool, args[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + tools, "LC_ALL=C"}
	if args[0] == "gcc" {
		// GCC embeds PWD in DWARF. Keep debug objects location independent.
		cmd.Env = append(cmd.Env, "PWD=/proc/self/cwd")
	}
	if log, err := cmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("%w: %s", err, log)
	}
	files := make([][]byte, len(a.Outputs))
	for i, name := range a.Outputs {
		p := filepath.Join(dir, name)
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
		files[i], err = os.ReadFile(p)
		if err != nil {
			return false, err
		}
	}
	if manifest != "" {
		mask, err := a.dependencies(dir)
		if err != nil {
			return false, err
		}
		key = e.objectKey(manifest, a.Inputs, mask)
		e.store.Put(manifest, mask)
	}
	if key != "" {
		e.store.Put(key, encodeOutputs(files))
	}
	return false, e.publish(a, files, dir)
}

func (e *executor) publish(a *action, files [][]byte, dir string) error {
	for i, name := range a.Outputs {
		out := e.files[name]
		out.data = files[i]
		out.digest = cache.Digest(out.data)
		dest := outputPath(name)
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
		if err := cache.WriteFile(dest, out.data, out.mode); err != nil {
			return err
		}
	}
	return nil
}

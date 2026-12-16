package build

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"fazel/internal/cache"
)

type unusedInputsList struct {
	Path  string
	Tools []string
}

// A run action may produce its own list, or consume a list from an earlier
// action (e.g. rules_js's layer splitter).
func (a *action) validateUnusedInputs() error {
	name := a.Run.UnusedInputs.Path
	if !slices.Contains(a.Outputs, name) && !slices.Contains(a.Inputs, name) {
		return fmt.Errorf("unused_inputs_list %s must be a declared input or output", name)
	}
	return nil
}

// Match complete exec paths: spaces are legal and a child of a tree does
// not make the whole tree unused.
func (a *action) usedInputs(dir string) ([]byte, error) {
	list := a.Run.UnusedInputs
	p := filepath.Join(dir, list.Path)
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected regular unused_inputs_list %s", list.Path)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	unused := make(map[string]bool)
	for line := range strings.SplitSeq(string(data), "\n") {
		unused[strings.TrimSpace(line)] = true
	}
	delete(unused, list.Path)
	for _, tool := range list.Tools {
		delete(unused, tool)
	}
	mask := make([]byte, len(a.Inputs))
	for i, input := range a.Inputs {
		if !unused[input] {
			mask[i] = 1
		}
	}
	return mask, nil
}

// The manifest binds the tool invocation and all declared paths. Another
// checkout replacing the hint can only cause a miss: the result also binds
// the mask and the digest and mode of every selected input.
func (e *executor) dependencyKey(manifest string, a *action, mask []byte) string {
	parts := []any{manifest, mask}
	for i, name := range a.inputs {
		if mask[i] != 0 {
			in := e.files[name]
			parts = append(parts, in.digest, in.mode)
		}
	}
	return cache.Key("object", parts)
}

func (a *action) dependencies(dir string) ([]byte, error) {
	if a.Depfile == "" {
		return a.usedInputs(dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, a.Depfile))
	if err != nil {
		return nil, err
	}
	// Supported labels contain no spaces or make escapes. Only the pinned
	// Nix compiler's immutable system headers may be outside the inputs.
	body, ok := strings.CutPrefix(string(data), a.Outputs[0]+":")
	if !ok {
		return nil, fmt.Errorf("unexpected dependency target in %s", a.Depfile)
	}
	used := make(map[string]bool)
	for _, file := range strings.Fields(strings.ReplaceAll(body, "\\\n", " ")) {
		name := filepath.Clean(file)
		if original, ok := a.headers.virtual[name]; ok {
			name = original
		}
		if !strings.HasPrefix(name, "/nix/store/") {
			used[name] = true
		}
	}
	mask := make([]byte, 1+len(a.headers.names))
	for i, name := range a.inputs {
		if used[name] {
			mask[i] = 1
			delete(used, name)
		}
	}
	for name := range used {
		return nil, fmt.Errorf("%s includes undeclared input %s", a.Inputs[0], name)
	}
	if mask[0] != 1 {
		return nil, fmt.Errorf("missing source in %s", a.Depfile)
	}
	return mask, nil
}

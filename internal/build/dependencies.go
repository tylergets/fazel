package build

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fazel/internal/cache"
)

// The manifest is a lookup hint, not an object identity. It binds the
// compiler, argv, source and *all* declared paths (including potential new
// includes). Object records also bind the mask and contents of each file
// GCC read. A concurrent checkout replacing the hint can only cause a miss.
func (e *executor) objectKey(manifest string, a *action, mask []byte) string {
	src := e.files[a.Inputs[0]]
	parts := []any{manifest, mask, src.digest, src.mode}
	for i, used := range mask[1:] {
		if used != 0 {
			in := e.files[a.headers.names[i]]
			parts = append(parts, in.digest, in.mode)
		}
	}
	return cache.Key("object", parts)
}

func (a *action) dependencies(dir string) ([]byte, error) {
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

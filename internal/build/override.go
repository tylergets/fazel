package build

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

type versionOverride struct {
	version, registry string
	patches           *overridePatches
}

// Root patches follow the registry's patches and have their own strip count.
// Store their bytes with the archive for fresh workers restoring a graph.
type overridePatches struct {
	Files    [][]byte
	Strip    int
	Commands []string `json:",omitempty"`
	Path     string   `json:",omitempty"`
}

func (r *resolver) singleVersionOverride(args starlark.Tuple, kwargs []starlark.Tuple) error {
	var name string
	var o versionOverride
	var labels, cmds stringList
	var strip int
	if err := starlark.UnpackArgs("single_version_override", args, kwargs,
		"module_name", &name, "version?", &o.version, "registry?", &o.registry,
		"patches?", &labels, "patch_cmds?", &cmds, "patch_strip?", &strip); err != nil {
		return err
	}
	if !validRepo(name) || o.version != "" && !validRepo(o.version) || strip < 0 {
		return fmt.Errorf("invalid single_version_override for %q version %q with patch_strip=%d", name, o.version, strip)
	}
	if _, exists := r.single[name]; exists || r.overrides[r.moduleRepo(name)] != "" {
		return fmt.Errorf("multiple overrides for module %q", name)
	}
	if o.registry != "" {
		root, ok := strings.CutPrefix(o.registry, "file://")
		if !ok || !path.IsAbs(root) {
			return fmt.Errorf("single_version_override for %s requires a local file:// registry, got %q", name, o.registry)
		}
		o.registry = root
	}
	if len(labels) > 0 {
		o.patches = &overridePatches{Strip: strip, Commands: cmds}
		if len(cmds) > 0 {
			o.patches.Path = os.Getenv("FAZEL_TOOL_PATH")
			r.a.graph.RepoEnv["FAZEL_TOOL_PATH"] = environmentKey("FAZEL_TOOL_PATH")
			if o.patches.Path == "" {
				o.patches.Path = os.Getenv("PATH")
				r.a.graph.RepoEnv["PATH"] = environmentKey("PATH")
			}
		}
		for _, text := range labels {
			if strings.HasPrefix(text, "@//") || strings.HasPrefix(text, "@@//") {
				text = strings.TrimLeft(text, "@")
			}
			l, err := parseLabel("", text)
			if err != nil {
				return fmt.Errorf("single_version_override for %s requires root patch labels: %w", name, err)
			}
			f, err := r.a.lookup(l.pkg)
			if err != nil {
				return err
			}
			if f.name == "" {
				return fmt.Errorf("no BUILD file for patch %s", text)
			}
			r.a.graph.Packages[l.pkg] = f.digest
			filename := path.Join(l.pkg, l.name)
			data, err := os.ReadFile(filename)
			if err != nil {
				return err
			}
			r.a.graph.Modules[filename] = cache.Digest(data)
			o.patches.Files = append(o.patches.Files, data)
		}
	}
	if r.single == nil {
		r.single = make(map[string]versionOverride)
	}
	r.single[name] = o
	return nil
}

// During discovery only the registry's MODULE.bazel is available. Filter
// mixed patches to that file, then apply the complete patches to the actual
// archive later if this module is selected and a target needs its sources.
func (p *overridePatches) patchModule(data []byte) ([]byte, error) {
	var dir string
	for _, patch := range p.Files {
		if !bytes.Contains(patch, []byte("MODULE.bazel")) {
			continue
		}
		if dir == "" {
			var err error
			dir, err = os.MkdirTemp("", "fazel-module-*")
			if err != nil {
				return nil, err
			}
			defer os.RemoveAll(dir)
			if err := os.WriteFile(path.Join(dir, "MODULE.bazel"), data, 0644); err != nil {
				return nil, err
			}
		}
		if err := applyPatches(dir, "MODULE.bazel", [][]byte{patch}, p.Strip, "--include=MODULE.bazel", "--allow-empty"); err != nil {
			return nil, err
		}
	}
	if dir == "" {
		return data, nil
	}
	return os.ReadFile(path.Join(dir, "MODULE.bazel"))
}

// Bazel accepts hunks with uneven or missing context anywhere in a file.
// GNU patch --fuzz=0 anchors a shorter trailing context at EOF. Git's
// --unidiff-zero removes that boundary assumption while still matching all
// supplied lines, and leaves no .orig or .rej files in the repository.
func applyPatches(dir, file string, patches [][]byte, strip int, options ...string) error {
	if len(patches) == 0 {
		return nil
	}
	// A relative --cache-dir may be inside the caller's Git checkout.
	// Never let git discover that checkout when processing archive paths.
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for i, patch := range patches {
		// Bazel reads the diff as lines, including a final unterminated one.
		if bytes.Contains(patch, []byte("\r\n")) {
			patch = bytes.ReplaceAll(patch, []byte("\r\n"), []byte("\n"))
		}
		if len(patch) > 0 && patch[len(patch)-1] != '\n' {
			patch = append(patch[:len(patch):len(patch)], '\n')
		}
		args := []string{"apply", "--unidiff-zero", "--whitespace=nowarn", fmt.Sprintf("-p%d", strip)}
		cmd := exec.Command("git", append(args, options...)...)
		cmd.Dir = root
		cmd.Env = []string{"GIT_CEILING_DIRECTORIES=" + filepath.Dir(root), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		cmd.Stdin = bytes.NewReader(patch)
		if log, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("patch %s (#%d): %w: %s", file, i+1, err, log)
		}
	}
	return nil
}

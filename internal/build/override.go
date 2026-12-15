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

type modulePin struct {
	version, registry string
	patches           *overridePatches
	archive           *archiveSource
}

// Root patches follow the registry's patches and have their own strip count.
// Store their bytes with the archive for fresh workers restoring a graph.
type overridePatches struct {
	Files    [][]byte
	Strip    int
	Commands []string `json:",omitempty"`
	Path     string   `json:",omitempty"`
}

func (r *resolver) pinModule(kind string, args starlark.Tuple, kwargs []starlark.Tuple) error {
	var name string
	var o modulePin
	var labels, cmds stringList
	var strip int
	var urls starlark.Value
	var integrity, digest, prefix, format string
	params := []any{"module_name", &name}
	if kind == "archive_override" {
		params = append(params, "urls", &urls, "integrity?", &integrity,
			"strip_prefix?", &prefix, "sha256?", &digest, "type?", &format)
	} else {
		params = append(params, "version?", &o.version, "registry?", &o.registry)
	}
	params = append(params, "patches?", &labels, "patch_cmds?", &cmds, "patch_strip?", &strip)
	if err := starlark.UnpackArgs(kind, args, kwargs, params...); err != nil {
		return err
	}
	if !validRepo(name) || o.version != "" && !validRepo(o.version) || strip < 0 {
		return fmt.Errorf("invalid %s for %q version %q with patch_strip=%d", kind, name, o.version, strip)
	}
	if _, exists := r.pins[name]; exists || r.overrides[r.moduleRepo(name)] != "" {
		return fmt.Errorf("multiple overrides for module %q", name)
	}
	if urls != nil {
		sources, err := downloadURLs(urls)
		if err != nil {
			return err
		}
		o.archive, err = pinnedArchive(sources[0], digest, integrity, prefix, format)
		if err != nil {
			return fmt.Errorf("archive_override for %s: %w", name, err)
		}
		o.archive.NPM, o.archive.Release, o.archive.Mirrors = publicOrigins(o.archive.File, sources)
	}
	if o.registry != "" {
		root, ok := strings.CutPrefix(o.registry, "file://")
		if !ok || !path.IsAbs(root) {
			return fmt.Errorf("single_version_override for %s requires a local file:// registry, got %q", name, o.registry)
		}
		o.registry = root
	}
	if len(labels) > 0 || o.archive != nil && len(cmds) > 0 {
		o.patches = &overridePatches{Strip: strip, Commands: cmds}
		if len(cmds) > 0 {
			o.patches.Path = repositoryToolPath(r.a.graph.RepoEnv)
		}
		for _, text := range labels {
			if strings.HasPrefix(text, "@//") || strings.HasPrefix(text, "@@//") {
				text = strings.TrimLeft(text, "@")
			}
			l, err := parseLabel("", text)
			if err != nil {
				return fmt.Errorf("%s for %s requires root patch labels: %w", kind, name, err)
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
	if o.archive != nil {
		o.archive.Override = o.patches
	}
	if r.pins == nil {
		r.pins = make(map[string]modulePin)
	}
	r.pins[name] = o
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

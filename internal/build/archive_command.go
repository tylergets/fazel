package build

import (
	"fmt"
	"io/fs"
	"os"
	"path"
)

// Some repository rules run a tool from the archive to generate companion
// files. Keep the command private to analysis: a worker restoring this graph
// should only need the pinned archive and the resulting additions.
type archiveCommand struct {
	source *archiveSource
	before map[string]string
}

func (w *repoWork) prepareArchiveCommand() error {
	base := path.Join(w.a.cacheDir, "repositories")
	if err := os.MkdirAll(base, 0755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(base, ".command-")
	if err != nil {
		return err
	}
	w.root, err = os.OpenRoot(dir)
	if err != nil {
		os.RemoveAll(dir)
		return err
	}
	w.referenceMetadata(w.archive.Files)
	if err := w.archive.populate(dir, w.a.repositoryCache); err != nil {
		return err
	}
	state := &archiveCommand{source: w.archive, before: map[string]string{}}
	w.archive, w.commandTree = nil, state
	return fs.WalkDir(w.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		state.before[name], err = w.archiveEntry(name, entry)
		return err
	})
}

func (w *repoWork) archiveEntry(name string, entry fs.DirEntry) (string, error) {
	if entry.IsDir() {
		return "dir", nil
	}
	info, err := entry.Info()
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		dest, err := w.root.Readlink(name)
		return "link:" + dest, err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("unsupported archive entry %q", name)
	}
	if stamp := archiveDigestKey(name, info); stamp != "" {
		return stamp, nil
	}
	digest, err := streamDigest(path.Join(w.root.Name(), name), nil)
	return info.Mode().String() + digest, err
}

func (w *repoWork) finishArchiveCommand() (*repository, error) {
	state := w.commandTree
	err := fs.WalkDir(w.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if prev, ok := state.before[name]; ok {
			now, err := w.archiveEntry(name, entry)
			if err != nil {
				return err
			}
			if now != prev {
				return fmt.Errorf("repository command modified archive entry %q", name)
			}
			delete(state.before, name)
			return nil
		}
		if !validPath(name) {
			return fmt.Errorf("invalid repository command output %q", name)
		}
		if entry.IsDir() {
			state.source.Files[name] = repoFile{Directory: true}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported repository command output %q", name)
		}
		data, err := w.root.ReadFile(name)
		if err != nil {
			return err
		}
		state.source.Files[name] = repoFile{Data: data, Exec: info.Mode() & 0111}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for name := range state.before {
		return nil, fmt.Errorf("repository command removed archive entry %q", name)
	}
	w.referenceMetadata(state.source.Files)
	repo := &repository{Archive: state.source}
	if repo.archiveReady(w.a.cacheDir) {
		return repo, nil
	}
	return repo, repo.publish(w.root.Name())
}

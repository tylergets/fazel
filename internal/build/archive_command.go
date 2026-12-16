package build

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"

	"fazel/internal/cache"
)

// Some repository rules run a tool from the archive to generate companion
// files. Keep the command private to analysis: a worker restoring this graph
// should only need the pinned archive and the resulting additions.
type archiveCommand struct {
	source *archiveSource
	before map[string]string
}

func (w *repoWork) prepareArchiveCommand() error {
	w.closeWalk()
	// Never let an arbitrary command mutate an inspection snapshot.
	if p := w.probe; p != nil && p.temp != "" {
		if err := p.publishBase(w.a.repositoryCache); err != nil {
			return err
		}
	}
	base := path.Join(w.a.store.Dir, "repositories")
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
	if err := (&repository{Archive: w.archive}).populate(dir, w.a.repositoryCache); err != nil {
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
	if stamp := cache.FileIdentity(name, info); stamp != "" {
		return stamp, nil
	}
	digest, err := streamDigest(path.Join(w.root.Name(), name), nil)
	return info.Mode().String() + digest, err
}

func (w *repoWork) finishArchiveCommand() (*repository, error) {
	state := w.commandTree
	var large []string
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
		if info.Size() >= cache.StreamThreshold {
			large = append(large, name)
			state.source.Files[name] = repoFile{Exec: info.Mode() & 0111}
			return nil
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
	// Provider mirrors can be much larger than the rest of the graph.
	// Publish their records before the graph that references them.
	for _, name := range large {
		file := state.source.Files[name]
		if err := file.storeBlob(w.root, name, w.a.repositoryCache); err != nil {
			return nil, err
		}
		state.source.Files[name] = file
	}
	w.referenceMetadata(state.source.Files)
	repo := &repository{Archive: state.source}
	if repo.archiveReady(w.a.store.Dir) {
		return repo, nil
	}
	return repo, repo.publish(w.root.Name())
}

func (file *repoFile) storeBlob(root *os.Root, name string, c repositoryCache) error {
	if c.progress != nil {
		defer c.progress.Activity("Caching " + path.Base(name))()
	}
	src := path.Join(root.Name(), name)
	digest, err := streamDigest(src, nil)
	if err != nil {
		return err
	}
	if err := c.store.PutFile(cache.Key("repository-file", digest), src, &file.Blob); err != nil {
		return err
	}
	if file.Blob != digest {
		return fmt.Errorf("repository command output changed: %s", name)
	}
	return nil
}

// Stream into the private extraction root. A local checksum failure may
// retry from HTTP; publish only after checking the recipe's digest too.
func (file repoFile) restoreBlob(root *os.Root, name string, c repositoryCache) error {
	if c.progress != nil {
		defer c.progress.Activity("Restoring " + path.Base(name))()
	}
	var digest string
	out := cache.Output{Digest: &digest, Unpack: func(src io.Reader) error {
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644|file.Exec&0111)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, src)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		return err
	}}
	data, ok := c.store.GetOutput(cache.Key("repository-file", file.Blob), &out)
	if !ok || data != nil || digest != file.Blob {
		return fmt.Errorf("missing or corrupt repository command output %q", name)
	}
	return nil
}

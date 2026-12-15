package build

import (
	"os"
	"path"

	"fazel/internal/cache"
)

// A repository rule may inspect the freshly extracted archive before
// writing its BUILD file. Keep that extraction private until we know the
// final recipe, rather than publishing and copying an entire SDK twice.
type archiveProbe struct {
	base    repository
	temp    string
	exposed bool
}

func (w *repoWork) primary() *archiveProbe {
	src := w.archive
	// A prefetched XZ digest is keyed by the base path. If overlays change
	// the destination, the promoted file gets a fresh digest on first use.
	if src == nil || src.Override != nil || len(src.Patches)+len(src.Overlay) != 0 ||
		len(src.Files)+len(src.Deleted)+len(src.Additional) != 0 {
		return nil
	}
	if w.probe == nil {
		base := *src
		base.Files = nil // subsequent ctx.file calls mutate this map
		p := &archiveProbe{base: repository{Archive: &base}}
		if p.base.archiveReady(w.a.store.Dir) {
			return nil
		}
		w.probe = p
	}
	return w.probe
}

// Remember small observations locally by pinned archive identity. Even
// after the extraction has become a different, overlaid tree, reanalysis
// can repeat the same VERSION read or missing scratch-directory check.
func (w *repoWork) inspectArchive(name, op string) ([]byte, error) {
	p := w.primary()
	var dir, key string
	local := cache.Store{Dir: w.a.store.Dir}
	if p != nil {
		key = cache.Key("archive-probe", []string{path.Base(p.base.localRoot), name, op})
		if data, ok := local.Get(key); ok {
			return data, nil
		}
		if p.temp == "" {
			tmp, err := p.base.prepareArchive(w.a.repositoryCache)
			if err != nil {
				return nil, err
			}
			p.temp = tmp
		}
		dir = p.temp
	} else {
		repo, err := w.finish()
		if err != nil {
			return nil, err
		}
		dir = repo.localRoot
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var data []byte
	if op == "read" {
		data, err = root.ReadFile(name)
	} else {
		stat := root.Stat
		if op == "lstat" {
			stat = root.Lstat
		}
		var kind repoPathKind
		kind, err = pathKind(stat(name))
		if kind != repoMissing {
			data = []byte{byte(kind)}
		}
	}
	if key != "" && err == nil && len(data) <= 64<<10 {
		local.Put(key, data)
	}
	return data, err
}

// A path interpolated into generated text must continue to identify an
// immutable snapshot. A path used only for .exists or ctx.read need not.
func (p *archiveProbe) publishBase(c repositoryCache) error {
	if p.temp == "" {
		return p.base.materializeArchive(c)
	}
	defer p.discard()
	return p.base.publish(p.temp)
}

func (p *archiveProbe) discard() {
	if p.temp != "" {
		os.RemoveAll(p.temp)
		p.temp = ""
	}
}

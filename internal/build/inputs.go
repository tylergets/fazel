package build

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"fazel/internal/cache"
)

// Keep small sources available for staging. For large input sets, bound the
// retained bytes independently of the number of files and requested jobs.
const sourceBudget = 32 << 20

const smallSource = 1 << 20

func (e *executor) readSources(names []string, jobs int, progress Progress) error {
	if len(names) == 0 {
		return nil
	}
	sources := make([]artifact, len(names))
	var retained atomic.Int64
	err := parallelInputs(len(names), min(jobs, 8), func(i int) error {
		err := e.readSource(&sources[i], names[i], &retained)
		if err == nil && progress != nil {
			progress.Advance()
		}
		return err
	})
	if err != nil {
		return err
	}
	for i, name := range names {
		e.files[name] = &sources[i]
	}
	return nil
}

func parallelInputs(count, jobs int, process func(int) error) error {
	var next atomic.Int64
	var firstErr error
	var once sync.Once
	read := func() {
		for {
			i := int(next.Add(1) - 1)
			if i >= count {
				return
			}
			if err := process(i); err != nil {
				once.Do(func() {
					firstErr = err
					next.Store(int64(count))
				})
				return
			}
		}
	}
	var wg sync.WaitGroup
	for i := 1; i < min(count, jobs); i++ {
		wg.Go(read)
	}
	read()
	wg.Wait()
	return firstErr
}

func (e *executor) readSource(in *artifact, name string, retained *atomic.Int64) error {
	src := e.repos.sourcePath(name)
	if src == "" {
		return fmt.Errorf("cannot locate %s: http_file requires BAZEL_DISTDIR", name)
	}
	repo, rel := splitRepository(name)
	r := e.repos[repo]
	if r != nil && r.Deferred != nil {
		member, ok := r.Deferred[rel]
		if !ok {
			return fmt.Errorf("unexpected input %s in deferred archive", name)
		}
		in.digest, in.mode = member.Digest, member.Mode
		return nil
	}
	if r != nil && r.Generated != nil {
		if file, ok := r.Generated[rel]; ok && r.PinnedTree != "" {
			if file.packed != nil {
				in.digest, in.mode = file.packed.Digest, 0444|file.Exec&0111
				return nil
			}
			if file.Download == nil {
				// The graph owns the verified bytes, even on a worker with
				// no repository tree. A nil artifact payload means read disk.
				in.data = file.Data
				if in.data == nil {
					in.data = []byte{}
				}
				in.digest, in.mode = cache.Digest(in.data), 0444|file.Exec&0111
				return nil
			}
			if r.download != nil {
				in.digest, in.mode = file.Download.SHA256, 0444|file.Exec&0111
				return nil
			}
		}
		if _, file := r.Generated[rel]; !file {
			// Patched npm imports expose the expanded package directory as
			// one source. Key only its members, not unrelated repo metadata.
			members := make(map[string]string)
			for path, file := range r.Generated {
				if child, ok := strings.CutPrefix(path, rel+"/"); ok {
					var digest string
					if file.Link != "" {
						digest = "link:" + file.Link
					} else if file.Metadata != nil {
						digest = file.Metadata.Digest
					} else if file.Download != nil {
						digest = file.Download.SHA256
					} else if file.packed != nil {
						digest = file.packed.Digest
					} else {
						digest = cache.Digest(file.Data)
					}
					members[child] = file.Exec.String() + digest
				}
			}
			if len(members) != 0 {
				in.digest = cache.Key("generated-directory", members)
				in.mode = os.ModeDir | 0555
				return nil
			}
		}
	}
	var memoDir string
	if r != nil && (r.Archive != nil || r.Generated != nil) {
		memoDir = e.store.Dir
	}
	if err := in.readSource(src, retained, memoDir); err != nil {
		return err
	}
	if name == javaBin {
		// The Nix store path identifies the JDK libraries behind the launcher.
		in.digest = cache.Key("java-runtime", []string{src, in.digest})
	}
	if r != nil && r.SHA256 != "" {
		if in.digest != r.SHA256 {
			return fmt.Errorf("%s: SHA-256 mismatch for %s", name, r.Download)
		}
		in.mode = 0444
	}
	if r != nil && r.Generated != nil {
		if pin := r.Generated[rel].Download; pin != nil && in.digest != pin.SHA256 {
			return fmt.Errorf("%s: SHA-256 mismatch for %s", name, pin.File)
		}
	}
	return nil
}

func (in *artifact) readSource(name string, retained *atomic.Int64, memoDir string) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	if info.IsDir() && memoDir != "" {
		in.mode = os.ModeDir | 0555
		in.digest, err = repositoryDirectory(name, "", memoDir)
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", name)
	}
	in.mode = 0444 | info.Mode()&0111
	if info.Size() <= smallSource && retained.Add(info.Size()) <= sourceBudget {
		// Read one extra byte to detect growth without a second stat or
		// allocating a second buffer if the file changes during this build.
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		data := make([]byte, info.Size()+1)
		n, err := io.ReadFull(f, data)
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return err
		}
		if int64(n) != info.Size() {
			return fmt.Errorf("%s changed during the build", name)
		}
		in.data = data[:n]
		in.digest = cache.Digest(in.data)
		return nil
	}
	in.digest, err = fileDigest(name, info, memoDir)
	return err
}

// An archive can expose a subdirectory as a source, e.g. rules_ts uses
// "package" as the input to copy_directory. Hash only that subtree and
// verify the bytes actually copied on a downstream action miss.
func repositoryDirectory(src, dest, memoDir string) (string, error) {
	type entry struct {
		Name   string
		Mode   os.FileMode
		Digest string
	}
	var entries []entry
	err := fs.WalkDir(os.DirFS(src), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			entries = append(entries, entry{Name: name, Mode: os.ModeDir})
			if dest != "" {
				return os.Mkdir(filepath.Join(dest, name), 0755)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported repository directory member %s", name)
		}
		item := entry{Name: name, Mode: 0444 | info.Mode()&0111}
		source := filepath.Join(src, name)
		if dest == "" {
			item.Digest, err = fileDigest(source, info, memoDir)
		} else {
			memo := ""
			if info.Size() > smallSource {
				memo = memoDir
			}
			item.Digest, err = stageFile(source, filepath.Join(dest, name), item.Mode, memo, nil)
		}
		entries = append(entries, item)
		return err
	})
	if err != nil {
		return "", err
	}
	return cache.Key("repository-directory", entries), nil
}

// Avoid streaming large SDK binaries on every graph and action hit.
// Only memoize files in immutable repository trees. Keep file identity
// local to this worker; only content hashes participate in shared keys.
func archiveMemo(name string, info os.FileInfo, memoDir string) (key, digest string) {
	if memoDir == "" || info.Size() <= smallSource {
		return "", ""
	}
	key = cache.FileIdentity(name, info)
	if key != "" {
		if data, ok := (cache.Store{Dir: memoDir}).Get(key); ok && len(data) == 2*sha256.Size {
			digest = string(data)
		}
	}
	return key, digest
}

func fileDigest(name string, info os.FileInfo, memoDir string) (string, error) {
	key, digest := archiveMemo(name, info, memoDir)
	if digest != "" {
		return digest, nil
	}
	digest, err := streamDigest(name, nil)
	if err == nil && key != "" {
		if after, statErr := os.Stat(name); statErr == nil && cache.FileIdentity(name, after) == key {
			cache.Store{Dir: memoDir}.Put(key, []byte(digest))
		}
	}
	return digest, err
}

func (e *executor) stageSource(in *artifact, name, dest string) error {
	repo, rel := splitRepository(name)
	r := e.repos[repo]
	src := e.repos.sourcePath(name)
	if r == nil || r.Archive == nil && r.Generated == nil {
		return in.stageVerified(src, dest, "")
	}
	if r.Generated != nil {
		c := repositoryCache{store: cache.Store{Dir: e.store.Dir}, offline: true}
		if in.mode.IsDir() {
			return r.writeGenerated(dest, rel+"/", c)
		}
		if file := r.Generated[rel]; file.packed != nil {
			data, err := file.contents(c)
			if err != nil {
				return err
			}
			return os.WriteFile(dest, data, in.mode)
		}
	}
	if r.download != nil {
		if _, err := os.Stat(src); os.IsNotExist(err) {
			// Stage straight from the distdir or download cache. Neither
			// is an immutable repository, so always check the copied bytes.
			src, err = r.download(r.Generated[rel].Download)
			if err != nil {
				return err
			}
			return in.stageVerified(src, dest, "")
		}
	}
	if r.unpack != nil {
		if err := r.unpack(); err != nil {
			return err
		}
	}
	if in.mode.IsDir() {
		digest, err := repositoryDirectory(src, dest, e.store.Dir)
		if err != nil {
			return err
		}
		if digest != in.digest {
			return fmt.Errorf("%s changed during the build", name)
		}
		return nil
	}
	return in.stageVerified(src, dest, e.store.Dir)
}

// Reread a source or restored artifact only on a downstream cache miss.
// Check the bytes actually staged, so a concurrent edit cannot poison the
// action cache under the digest computed during the input phase.
func (in *artifact) stageVerified(src, dest, memoDir string) error {
	digest, err := stageFile(src, dest, in.mode, memoDir, in)
	if err != nil {
		return err
	}
	if digest != in.digest {
		return fmt.Errorf("%s changed during the build", src)
	}
	return nil
}

func stageFile(src, dest string, mode os.FileMode, memoDir string, in *artifact) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return "", err
	}
	var digest string
	if memoDir != "" || in != nil && in.restoreKey != "" {
		digest, err = cloneVerified(f, out, memoDir, in)
	}
	if digest == "" && err == nil {
		digest, err = copyDigest(f, out)
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return digest, err
}

var inputBuffers = sync.Pool{New: func() any { return new([64 << 10]byte) }}

func streamDigest(name string, dst io.Writer) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return copyDigest(f, dst)
}

func copyDigest(f io.Reader, dst io.Writer) (string, error) {
	h := sha256.New()
	if dst == nil {
		dst = h
	} else {
		dst = io.MultiWriter(dst, h)
	}
	buf := inputBuffers.Get().(*[64 << 10]byte)
	defer inputBuffers.Put(buf)
	// Hide File.WriteTo so CopyBuffer uses the reusable buffer.
	if _, err := io.CopyBuffer(dst, struct{ io.Reader }{f}, buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

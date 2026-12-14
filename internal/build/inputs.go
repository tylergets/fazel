package build

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"fazel/internal/cache"
)

// Keep small sources available for staging. For large input sets, bound the
// retained bytes independently of the number of files and requested jobs.
const sourceBudget = 32 << 20

func (e *executor) readSources(names []string, jobs int) error {
	if len(names) == 0 {
		return nil
	}
	sources := make([]artifact, len(names))
	var retained atomic.Int64
	err := parallelInputs(len(names), min(jobs, 8), func(i int) error {
		return e.repos.readSource(&sources[i], names[i], &retained)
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

func (repos repositories) readSource(in *artifact, name string, retained *atomic.Int64) error {
	src := repos.sourcePath(name)
	if src == "" {
		return fmt.Errorf("cannot locate %s: http_file requires BAZEL_DISTDIR", name)
	}
	if err := in.readSource(src, retained); err != nil {
		return err
	}
	if name == javaBin {
		// The Nix store path identifies the JDK libraries behind the launcher.
		in.digest = cache.Key("java-runtime", []string{src, in.digest})
	}
	if repo, _ := splitRepository(name); repo != "" {
		if r := repos[repo]; r != nil && r.SHA256 != "" {
			if in.digest != r.SHA256 {
				return fmt.Errorf("%s: SHA-256 mismatch for %s", name, r.Download)
			}
			in.mode = 0444
		}
	}
	return nil
}

func (in *artifact) readSource(name string, retained *atomic.Int64) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", name)
	}
	in.mode = 0444 | info.Mode()&0111
	if info.Size() <= 1<<20 && retained.Add(info.Size()) <= sourceBudget {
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
	in.digest, err = streamDigest(name, nil)
	return err
}

// Reread a source or restored artifact only on a downstream cache miss.
// Check the bytes actually staged, so a concurrent edit cannot poison the
// action cache under the digest computed during the input phase.
func (in *artifact) stageVerified(src, dest string) error {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, in.mode)
	if err != nil {
		return err
	}
	digest, err := streamDigest(src, f)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if digest != in.digest {
		return fmt.Errorf("%s changed during the build", src)
	}
	return closeErr
}

var inputBuffers = sync.Pool{New: func() any { return new([64 << 10]byte) }}

func streamDigest(name string, dst io.Writer) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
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

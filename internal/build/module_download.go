package build

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

// Extensions can request a manifest before they know any archive hashes.
// Key small, non-executable metadata by the entire URL, never by a common
// filename such as manifest.json. Never send it to the remote action cache.
var rustChecksum = regexp.MustCompile(`^https://static\.rust-lang\.org/dist/([0-9]{4}-[0-9]{2}-[0-9]{2}/)?[a-zA-Z0-9_.+-]+\.tar\.xz\.sha256$`)
var nodeChecksums = regexp.MustCompile(nodeDist + `SHASUMS256\.txt$`)
var tofuChecksums = regexp.MustCompile(`^https://github\.com/opentofu/opentofu/releases/download/v([0-9]+\.[0-9]+\.[0-9]+)/tofu_([0-9]+\.[0-9]+\.[0-9]+)_SHA256SUMS$`)

func tofuRelease(raw string) string {
	if m := tofuChecksums.FindStringSubmatch(raw); m != nil && m[1] == m[2] {
		return m[1]
	}
	return ""
}

func validateTofuChecksums(version string, data []byte) error {
	seen := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != 64 || !strings.HasPrefix(name, "tofu_"+version+"_") || !validPath(name) || path.Base(name) != name || seen[name] {
			return fmt.Errorf("invalid OpenTofu %s checksum list", version)
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return fmt.Errorf("invalid OpenTofu checksum for %s", name)
		}
		seen[name] = true
	}
	return nil
}

const goReleaseIndex = "https://go.dev/dl/?mode=json&include=all"

// Gazelle prefetches versioned go.mod files before running go list -m.
// Restrict implicit fetches to the public proxy and its escaped module
// paths. Never put a private GOPROXY URL or credentials into the graph.
const goProxy = "https://proxy.golang.org/"

var goModPath = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*\.[a-z0-9-]+/([a-z0-9._!~+-]+/)*@v/v[0-9]+\.[0-9]+\.[0-9]+[a-z0-9!._+-]*\.mod$`)
var moduleDirective = regexp.MustCompile(`(?m)^[ \t]*module[ \t]+[^ \t\r\n]+`)

func goModURL(raw string) bool {
	name, ok := strings.CutPrefix(raw, goProxy)
	return ok && goModPath.MatchString(name) && path.Clean(name) == name
}

func checkGoMod(raw string, data []byte, digest string) error {
	if bytes.IndexByte(data, 0) >= 0 || !moduleDirective.Match(data) {
		return fmt.Errorf("invalid go.mod metadata: %s", raw)
	}
	if digest != "" && !strings.EqualFold(cache.Digest(data), digest) {
		return fmt.Errorf("SHA-256 mismatch for %s", raw)
	}
	return nil
}

var errOfflineMetadata = errors.New("repository downloads disabled")
var errMissingIndex = errors.New("index absent from Ubuntu snapshot")

// A 404 for an optional encoding in an immutable historical snapshot is
// different from a transport failure. Don't cache future or recent dates.
func historicalIndex(raw string) bool {
	stamp, _, _ := strings.Cut(strings.TrimPrefix(raw, "https://snapshot.ubuntu.com/ubuntu/"), "/")
	when, err := time.Parse("20060102T150405Z", stamp)
	return err == nil && time.Since(when) > 24*time.Hour && ubuntuIndex.MatchString(raw)
}

func (c repositoryCache) localMetadata(raw string) ([]byte, error) {
	if local, err := distPath("metadata-" + cache.Digest([]byte(raw))); err == nil {
		if data, err := os.ReadFile(local); !os.IsNotExist(err) {
			return data, err
		}
	}
	if data, ok := (cache.Store{Dir: c.store.Dir}).Get(cache.Key("module-metadata", raw)); ok {
		return data, nil
	}
	return nil, os.ErrNotExist
}

// A fresh worker may have the graph but none of its public release
// manifests. Check local inputs first, then fetch only missing manifests
// through the same URL and content checks as a cold analysis.
func (c repositoryCache) matchMetadata(inputs map[string]string) bool {
	var missing []string
	for raw, digest := range inputs {
		data, err := c.localMetadata(raw)
		if os.IsNotExist(err) {
			if digest == "404" && historicalIndex(raw) {
				continue
			}
			if digest == "" {
				if !c.offline {
					return false // retry an optional download skipped offline
				}
				continue
			}
			if c.offline {
				return false
			}
			missing = append(missing, raw)
		} else if err != nil || cache.Digest(data) != digest {
			return false
		}
	}
	if len(missing) == 0 {
		return true
	}
	return parallelInputs(len(missing), min(c.jobs, 8), func(i int) error {
		raw := missing[i]
		data, err := c.moduleMetadata(raw, inputs[raw])
		if err != nil {
			return err
		}
		if cache.Digest(data) != inputs[raw] {
			return fmt.Errorf("metadata changed: %s", raw)
		}
		return nil
	}) == nil
}

func (c repositoryCache) moduleMetadata(raw, digest string) (_ []byte, err error) {
	checksum := rustChecksum.MatchString(raw)
	node := nodeChecksums.MatchString(raw)
	tofu := tofuRelease(raw)
	mod := goModURL(raw)
	index := ubuntuIndex.MatchString(raw)
	if !index && !mod && !checksum && !node && tofu == "" && raw != goReleaseIndex && (releaseURL(raw) == "" || !strings.HasSuffix(raw, ".json")) {
		return nil, fmt.Errorf("module download requires sha256 or integrity")
	}
	if data, err := c.localMetadata(raw); !os.IsNotExist(err) {
		if err == nil && index {
			err = checkUbuntuIndex(raw, data, digest)
		}
		if err == nil && mod {
			err = checkGoMod(raw, data, digest)
		}
		if err == nil && tofu != "" {
			err = validateTofuChecksums(tofu, data)
		}
		if err == nil && raw == goReleaseIndex && !validGoIndex(data) {
			return nil, fmt.Errorf("invalid cached Go SDK index: %s", raw)
		}
		return data, err
	}
	if c.offline {
		return nil, fmt.Errorf("missing %s; %w", raw, errOfflineMetadata)
	}
	var transfer Transfer
	if c.progress != nil {
		name := path.Base(raw)
		if raw == goReleaseIndex {
			name = "Go SDK versions"
		} else if mod {
			name = strings.TrimPrefix(raw, goProxy)
		}
		finish := c.progress.Download("metadata "+name, &transfer)
		defer func() { finish(err) }()
	}
	resp, err := registryClient.Get(raw)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && index && historicalIndex(raw) {
		return nil, fmt.Errorf("%w: %s", errMissingIndex, raw)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", raw, resp.Status)
	}
	transfer.Total.Store(resp.ContentLength)
	limit := 4 << 20
	if index {
		limit = 64 << 20
	}
	data, err := io.ReadAll(io.TeeReader(io.LimitReader(resp.Body, int64(limit)+1), &transfer))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("module metadata too large: %s", raw)
	}
	if index {
		if err := checkUbuntuIndex(raw, data, digest); err != nil {
			return nil, err
		}
	} else if mod {
		if err := checkGoMod(raw, data, digest); err != nil {
			return nil, err
		}
	} else if tofu != "" {
		if err := validateTofuChecksums(tofu, data); err != nil {
			return nil, err
		}
	} else if checksum || node {
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			sum, name, _ := strings.Cut(line, " ")
			if _, err := hex.DecodeString(sum); err != nil || len(sum) != 64 || node && !validPath(strings.TrimSpace(name)) {
				return nil, fmt.Errorf("invalid checksum file: %s", raw)
			}
		}
	} else if raw == goReleaseIndex {
		if !validGoIndex(data) {
			return nil, fmt.Errorf("invalid Go SDK index: %s", raw)
		}
	} else if !json.Valid(data) {
		return nil, fmt.Errorf("invalid JSON metadata: %s", raw)
	}
	cache.Store{Dir: c.store.Dir}.Put(cache.Key("module-metadata", raw), data)
	return data, nil
}

// rules_distroless probes several encodings before it knows the integrity.
// Reject error pages before caching; the upstream extension decompresses
// and parses the winning index, and its package downloads require pins.
func checkUbuntuIndex(raw string, data []byte, digest string) error {
	var magic string
	switch path.Ext(raw) {
	case ".xz":
		magic = "\xfd7zXZ\x00"
	case ".gz":
		magic = "\x1f\x8b\x08"
	case ".bz2":
		magic = "BZh"
	default:
		if path.Base(raw) == "Packages" {
			magic = "Package: "
		} else if !bytes.Contains(data, []byte("\n")) || bytes.ContainsAny(data, "<>\x00") {
			return fmt.Errorf("invalid Contents index: %s", raw)
		}
	}
	if !bytes.HasPrefix(data, []byte(magic)) {
		return fmt.Errorf("invalid Ubuntu index: %s", raw)
	}
	if digest != "" && cache.Digest(data) != digest {
		return fmt.Errorf("SHA-256 mismatch for %s", raw)
	}
	return nil
}

// rules_go expects an array of releases, not a proxy's JSON error object.
// The selected archive still requires its own checksum on extraction.
func validGoIndex(data []byte) bool {
	return len(data) != 0 && data[0] == '[' && json.Valid(data)
}

// Only fetch in parallel. The calling Starlark thread publishes files and
// updates graph inputs when it waits for the result.
func startDownload[T any](w *repoWork, block bool, fetch func() (T, error)) func() (T, error) {
	if block {
		return fetch
	}
	if w.slots == nil {
		w.slots = make(chan struct{}, max(1, min(8, w.a.jobs)))
	}
	var value T
	var err error
	done := make(chan struct{})
	w.slots <- struct{}{}
	w.transfers.Go(func() {
		defer close(done)
		defer func() { <-w.slots }()
		value, err = fetch()
	})
	return func() (T, error) {
		<-done
		return value, err
	}
}

func (w *repoWork) download(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var urls, target starlark.Value
	var digest, integrity, canonical string
	var executable, allowFail bool
	var auth, headers *starlark.Dict
	block := true
	if len(args) > 4 {
		return nil, fmt.Errorf("download supports at most four positional arguments")
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "url", &urls, "output", &target,
		"sha256?", &digest, "executable?", &executable, "allow_fail?", &allowFail, "canonical_id?", &canonical,
		"auth?", &auth, "integrity?", &integrity, "headers?", &headers, "block?", &block); err != nil {
		return nil, err
	}
	sources, err := downloadURLs(urls)
	if err != nil {
		return nil, err
	}
	raw := sources[0]
	output, err := w.relativePath(target)
	if err != nil {
		return nil, err
	}
	var complete func() (starlark.Value, error)
	public := publicDownload(auth, headers)
	// The first resolution returns SHA-256 facts; the next one supplies
	// those pins for the same URLs. Share the URL cache across both calls.
	mod := w.module && public && !executable && integrity == "" && goModURL(raw)
	if !mod && (digest != "" || integrity != "") {
		complete, err = w.pinnedDownload(sources, output, digest, integrity, executable, public, block)
		if err != nil {
			return nil, err
		}
	} else {
		// rules_go first tries the index in its extension, then requires
		// it in the selected SDK repository if no version facts were found.
		if executable || !public || !w.module && raw != goReleaseIndex && tofuRelease(raw) == "" {
			return nil, fmt.Errorf("download %s requires exactly one of sha256 and integrity", path.Base(raw))
		}
		w.dynamicInputs = true
		fetch := startDownload(w, block, func() ([]byte, error) { return w.a.moduleMetadata(raw, digest) })
		complete = func() (starlark.Value, error) {
			data, err := fetch()
			if w.a.graph.Metadata == nil {
				w.a.graph.Metadata = make(map[string]string)
			}
			if allowFail && errors.Is(err, errMissingIndex) {
				w.a.graph.Metadata[raw] = "404"
				return record("download_result", starlark.StringDict{"success": starlark.False}), nil
			}
			if allowFail && errors.Is(err, errOfflineMetadata) {
				// rules_go tolerates an absent index offline. Cache that choice
				// only while downloads stay disabled and the index stays absent.
				w.a.graph.Metadata[raw] = ""
				return record("download_result", starlark.StringDict{"success": starlark.False}), nil
			}
			if err != nil {
				return nil, err
			}
			sum := cache.Digest(data)
			w.a.graph.Metadata[raw] = sum
			if _, err := w.writeData(output, data, false); err != nil {
				return nil, err
			}
			if !w.module {
				if w.metadata == nil {
					w.metadata = map[string]metadataFile{}
				}
				w.metadata[output] = metadataFile{URL: raw, Digest: sum}
			}
			return downloadResult(sum, ""), nil
		}
	}
	wait := sync.OnceValues(func() (starlark.Value, error) {
		result, err := complete()
		if err != nil && allowFail {
			// A transient failure can change the extension's fallback.
			w.a.downloadFailed = true
			w.dynamicInputs = true
			return record("download_result", starlark.StringDict{"success": starlark.False}), nil
		}
		return result, err
	})
	if block {
		return wait()
	}
	return record("download_token", starlark.StringDict{
		"wait": starlark.NewBuiltin("wait", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if err := starlark.UnpackArgs("wait", args, kwargs); err != nil {
				return nil, err
			}
			return wait()
		}),
	}), nil
}

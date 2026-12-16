package build

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"fazel/internal/cache"
)

// Preserve only recognized public archive URLs in recipes. Never send
// repository headers, credentials or private registry URLs to another worker.
var npmTarball = regexp.MustCompile(`^https://registry\.npmjs\.org/(@[a-zA-Z0-9._~-]+/)?[a-zA-Z0-9._~-]+/-/[a-zA-Z0-9._+~-]+\.tgz$`)

func npmURL(raw string) string {
	if npmTarball.MatchString(raw) {
		return raw
	}
	return ""
}

const githubRepo = `^https://github\.com/[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+/`

var githubAsset = regexp.MustCompile(githubRepo + `releases/download/[a-zA-Z0-9_.+-]+/[a-zA-Z0-9_.+-]+$`)
var githubSource = regexp.MustCompile(githubRepo + `archive/(refs/(tags|heads)/)?[a-zA-Z0-9_.+-]+\.(tar\.gz|zip)$`)

const nodeDist = `^https://nodejs\.org/dist/(v[0-9]+\.[0-9]+\.[0-9]+)/`

var nodeArchive = regexp.MustCompile(nodeDist + `node-(v[0-9]+\.[0-9]+\.[0-9]+)-[a-z0-9-]+\.(tar\.xz|tar\.gz|zip)$`)

// rules_go supplies the archive name and SHA-256 from extension facts or
// the Go release index. Only SDK archives on the official distribution host
// can be fetched directly, including on a worker restoring a cached recipe.
var goArchive = regexp.MustCompile(`^https://dl\.google\.com/go/go[0-9]+\.[0-9]+(\.[0-9]+|(beta|rc)[0-9]+)?\.[a-z0-9]+-[a-z0-9]+\.(tar\.gz|zip)$`)

const ubuntuSnapshot = `^https://snapshot\.ubuntu\.com/ubuntu/[0-9]{8}T[0-9]{6}Z/`
const ubuntuComponent = `(main|restricted|universe|multiverse)/`

var ubuntuIndex = regexp.MustCompile(ubuntuSnapshot + `dists/[a-z][a-z0-9-]*/` + ubuntuComponent + `(binary-[a-z0-9]+/Packages|Contents-[a-z0-9]+)(\.(xz|gz|bz2))?$`)
var ubuntuPackage = regexp.MustCompile(ubuntuSnapshot + `pool/` + ubuntuComponent + `[a-z0-9]+/[a-z0-9][a-z0-9+.-]*/[a-z0-9][a-zA-Z0-9_.+~-]*\.deb$`)

func releaseURL(raw string) string {
	if (githubAsset.MatchString(raw) || githubSource.MatchString(raw)) && validPath(strings.TrimPrefix(raw, "https://github.com/")) {
		return raw
	}
	if m := nodeArchive.FindStringSubmatch(raw); m != nil && m[1] == m[2] {
		return raw
	}
	if goArchive.MatchString(raw) || ubuntuPackage.MatchString(raw) || ubuntuIndex.MatchString(raw) {
		return raw
	}
	return ""
}

var npmClient = http.Client{
	Timeout: 2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

var registryClient = http.Client{
	Timeout: 2 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// GitHub serves release assets and source archives from separate
		// hosts. Never follow a registry redirect to plaintext HTTP.
		u := req.URL
		host := via[0].URL.Host
		github := host == "github.com" && (u.Host == "release-assets.githubusercontent.com" || u.Host == "codeload.github.com" || u.Host == "objects.githubusercontent.com")
		arm := host == "gitlab.arm.com" && u.Host == "gitlabcommunity-eu1-eu-west-1-prod-packages.s3.eu-west-1.amazonaws.com"
		if len(via) >= 5 || u.Scheme != "https" || u.User != nil || u.Host != host && !github && !arm {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

// Share the request's download policy across configurations and restores.
// It controls where to look for bytes, never the resulting graph or keys.
type repositoryCache struct {
	store    cache.Store
	jobs     int
	offline  bool
	progress Progress
}

// Workers only count bytes. The UI samples at its own refresh rate, even
// when a server omits Content-Length or is still sending response headers.
type Transfer struct {
	Received, Total atomic.Int64
}

func (t *Transfer) Write(p []byte) (int, error) {
	t.Received.Add(int64(len(p)))
	return len(p), nil
}

// Multiple modules and versions may use the same basename. Prefer the
// scoped path, then try the flat distdir and finally the checksum cache.
func (src *archiveSource) registryCandidates() []string {
	var files []string
	if local, err := distPath(src.File); err == nil {
		dir := path.Dir(src.RegistrySource)
		module := path.Join(path.Base(path.Dir(dir)), path.Base(dir))
		if validPath(module) && strings.Count(module, "/") == 1 {
			files = append(files, path.Join(path.Dir(local), "modules", module, src.File))
		}
		files = append(files, local)
	}
	return files
}

func (c repositoryCache) registryArchive(src *archiveSource, refresh bool) (string, error) {
	// Only fetch a URL present in local registry metadata, with the same
	// pin as the recipe. Never take a fetch URL from a remote action cache.
	if !strings.HasSuffix(src.RegistrySource, "/source.json") || !validPath(strings.TrimPrefix(src.RegistrySource, "file:///")) {
		return "", fmt.Errorf("invalid registry source path %q", src.RegistrySource)
	}
	data, err := registryFile(src.RegistrySource)
	if err != nil {
		return "", err
	}
	var meta struct{ URL, Integrity string }
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", err
	}
	u, err := url.Parse(meta.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || path.Base(u.Path) != src.File {
		return "", fmt.Errorf("%s missing from BAZEL_DISTDIR; expected a public HTTPS registry archive", src.File)
	}
	algorithm, want, err := parseIntegrity(meta.Integrity)
	if err != nil {
		return "", err
	}
	if algorithm == crypto.SHA256 && hex.EncodeToString(want) != src.SHA256 || algorithm != crypto.SHA256 && meta.Integrity != src.Integrity {
		return "", fmt.Errorf("registry pin changed for %s", src.File)
	}
	key := cache.Key("registry-archive", []string{algorithm.String(), hex.EncodeToString(want)})
	if refresh {
		return c.fetchFresh(&registryClient, "registry", key, src.File, meta.URL, algorithm, want)
	}
	return c.fetch(&registryClient, "registry", key, src.File, meta.URL, algorithm, want)
}

func (c repositoryCache) downloadPath(pin *downloadedFile) (string, error) {
	if len(pin.Mirrors) == 0 {
		return c.downloadOne(pin)
	}
	// A later origin can have a different local cache key (e.g. a Go
	// SDK mirrored on GitHub). Try all local keys before any network I/O.
	if !c.offline {
		local := c
		local.offline = true
		if file, err := local.tryOrigins(pin); err == nil {
			return file, nil
		}
	}
	return c.tryOrigins(pin)
}

func (c repositoryCache) tryOrigins(pin *downloadedFile) (string, error) {
	file, failures := c.downloadOne(pin)
	if failures == nil {
		return file, nil
	}
	for _, raw := range pin.Mirrors {
		// Recipes can come from another worker. Recheck every URL here.
		candidate := *pin
		candidate.Release, candidate.NPM = releaseURL(raw), npmURL(raw)
		if candidate.Release == "" && candidate.NPM == "" {
			return "", fmt.Errorf("invalid download mirror for %s", pin.File)
		}
		file, err := c.downloadOne(&candidate)
		if err == nil {
			return file, nil
		}
		failures = errors.Join(failures, err)
	}
	return "", failures
}

// Different releases of a tool often have identical basenames. Treat a
// distdir collision as a miss, never as permission to use the wrong bytes.
func (c repositoryCache) downloadOne(pin *downloadedFile) (string, error) {
	if pin.Release == "" {
		return c.pinnedPath(pin.File, pin.NPM, pin.SHA256, pin.Integrity)
	}
	if releaseURL(pin.Release) == "" || path.Base(pin.Release) != pin.File {
		return "", fmt.Errorf("invalid release URL for %s", pin.File)
	}
	algorithm := crypto.SHA256
	want, err := hex.DecodeString(pin.SHA256)
	if pin.Integrity != "" {
		algorithm, want, err = parseIntegrity(pin.Integrity)
	}
	if err != nil || len(want) != algorithm.Size() {
		return "", fmt.Errorf("invalid release checksum for %s", pin.File)
	}
	expected := hex.EncodeToString(want)
	var actual string
	if local, err := distPath(pin.File); err == nil {
		if info, err := os.Stat(local); err == nil && info.Mode().IsRegular() {
			if algorithm == crypto.SHA256 {
				actual, err = fileDigest(local, info, c.store.Dir)
			} else {
				f, openErr := os.Open(local)
				if openErr != nil {
					return "", openErr
				}
				h := algorithm.New()
				_, err = io.Copy(h, f)
				f.Close()
				actual = hex.EncodeToString(h.Sum(nil))
			}
			if err != nil || actual == expected {
				return local, err
			}
		}
	}
	kind := "github-release"
	if strings.HasPrefix(pin.Release, "https://nodejs.org/") {
		kind = "node-release"
	} else if strings.HasPrefix(pin.Release, "https://dl.google.com/go/") {
		kind = "go-release"
	} else if strings.HasPrefix(pin.Release, "https://snapshot.ubuntu.com/") {
		kind = "ubuntu-snapshot"
	}
	key := cache.Key(kind, []string{algorithm.String(), expected})
	source, err := c.fetch(&registryClient, "releases", key, pin.File, pin.Release, algorithm, want)
	if err != nil && actual != "" {
		return "", fmt.Errorf("download checksum mismatch for %s in BAZEL_DISTDIR (got %s, want %s); %w", pin.File, actual, expected, err)
	}
	return source, err
}

// The distdir may be a read-only Nix store path. Fall back to a verified
// local download keyed by the pin, not just the (possibly shared) basename.
func (c repositoryCache) pinnedPath(file, raw, digest, integrity string) (string, error) {
	local, err := distPath(file)
	if raw == "" {
		return local, err
	}
	if npmURL(raw) == "" || path.Base(raw) != file {
		return "", fmt.Errorf("invalid npm tarball URL for %s", file)
	}
	if err == nil {
		if _, err := os.Stat(local); !os.IsNotExist(err) {
			return local, err
		}
	}
	algorithm := crypto.SHA256
	var want []byte
	if integrity != "" {
		algorithm, want, err = parseIntegrity(integrity)
		if err != nil {
			return "", err
		}
	} else {
		want, err = hex.DecodeString(digest)
		if err != nil || len(want) != sha256.Size {
			return "", fmt.Errorf("invalid npm SHA-256 for %s", file)
		}
	}
	key := cache.Key("npm-tarball", []string{raw, algorithm.String(), hex.EncodeToString(want)})
	return c.fetch(&npmClient, "npm", key, file, raw, algorithm, want)
}

func (c repositoryCache) fetch(client *http.Client, namespace, key, file, raw string, algorithm crypto.Hash, want []byte) (_ string, err error) {
	dest := path.Join(c.store.Dir, namespace, key)
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		return dest, err
	}
	return c.fetchFresh(client, namespace, key, file, raw, algorithm, want)
}

func (c repositoryCache) fetchFresh(client *http.Client, namespace, key, file, raw string, algorithm crypto.Hash, want []byte) (_ string, err error) {
	dir := path.Join(c.store.Dir, namespace)
	dest := path.Join(dir, key)
	if c.offline {
		return "", fmt.Errorf("no matching %s in BAZEL_DISTDIR or cache; repository downloads disabled", file)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	var transfer *Transfer
	if c.progress != nil {
		name := file
		if namespace == "npm" {
			pkg, _, _ := strings.Cut(strings.TrimPrefix(raw, "https://registry.npmjs.org/"), "/-/")
			name = path.Join(path.Dir(pkg), file)
		}
		transfer = new(Transfer)
		finish := c.progress.Download(namespace+" "+name, transfer)
		defer func() { finish(err) }()
	}
	resp, err := client.Get(raw)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch %s: %s", raw, resp.Status)
	}
	tmp, err := os.CreateTemp(dir, ".download-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	sum := algorithm.New()
	writers := []io.Writer{tmp, sum}
	if transfer != nil {
		transfer.Total.Store(resp.ContentLength)
		writers = append(writers, transfer)
	}
	_, err = io.Copy(io.MultiWriter(writers...), resp.Body)
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if !bytes.Equal(sum.Sum(nil), want) {
		return "", fmt.Errorf("%s mismatch for %s from %s (got %x, want %x)", algorithm, file, namespace, sum.Sum(nil), want)
	}
	return dest, os.Rename(tmp.Name(), dest)
}

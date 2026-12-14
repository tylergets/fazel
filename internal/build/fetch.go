package build

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"fazel/internal/cache"
)

// Preserve only public npm tarball URLs in repository recipes. Never send
// repository headers, credentials or private registry URLs to another worker.
var npmTarball = regexp.MustCompile(`^https://registry\.npmjs\.org/(@[a-zA-Z0-9._~-]+/)?[a-zA-Z0-9._~-]+/-/[a-zA-Z0-9._+~-]+\.tgz$`)

func npmURL(raw string) string {
	if npmTarball.MatchString(raw) {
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
		if len(via) >= 5 || u.Scheme != "https" || u.User != nil || u.Host != host && !github {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

// Share the request's download policy across configurations and restores.
// It controls where to look for bytes, never the resulting graph or keys.
type repositoryCache struct {
	cacheDir string
	jobs     int
	offline  bool
}

func (c repositoryCache) archivePath(src *archiveSource) (string, error) {
	if src.RegistrySource == "" || src.NPM != "" {
		return c.pinnedPath(src.File, src.NPM, src.SHA256, src.Integrity)
	}
	if local, err := distPath(src.File); err == nil {
		if _, err := os.Stat(local); !os.IsNotExist(err) {
			return local, err
		}
	}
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
	return c.fetch(&registryClient, "registry", key, src.File, meta.URL, algorithm, want)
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

func (c repositoryCache) fetch(client *http.Client, namespace, key, file, raw string, algorithm crypto.Hash, want []byte) (string, error) {
	dir := path.Join(c.cacheDir, namespace)
	dest := path.Join(dir, key)
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		return dest, err
	}
	if c.offline {
		return "", fmt.Errorf("%s missing from BAZEL_DISTDIR and cache; repository downloads disabled", file)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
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
	_, err = io.Copy(io.MultiWriter(tmp, sum), resp.Body)
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if !bytes.Equal(sum.Sum(nil), want) {
		return "", fmt.Errorf("%s mismatch for %s", algorithm, file)
	}
	return dest, os.Rename(tmp.Name(), dest)
}

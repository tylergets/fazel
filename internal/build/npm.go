package build

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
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

// Share the request's download policy across configurations and restores.
// It controls where to look for bytes, never the resulting graph or keys.
type repositoryCache struct {
	cacheDir string
	jobs     int
	offline  bool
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
	dir := path.Join(c.cacheDir, "npm")
	dest := path.Join(dir, cache.Key("npm-tarball", []string{raw, algorithm.String(), hex.EncodeToString(want)}))
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		return dest, err
	}
	if c.offline {
		return "", fmt.Errorf("%s missing from BAZEL_DISTDIR and cache; repository downloads disabled", file)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	resp, err := npmClient.Get(raw)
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

package integration_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"fazel/internal/build"
	"fazel/internal/cache"
)

const goSDKModule = `bazel_dep(name="rules_go", version="0.65.0")
bazel_dep(name="platforms", version="1.1.0")
bazel_dep(name="rules_cc", version="0.2.30")
bazel_dep(name="rules_shell", version="0.10.0")
go_sdk = use_extension("@rules_go//go:extensions.bzl", "go_sdk")
go_sdk.download(name="go_sdk", version="1.27.4")
use_repo(go_sdk, "go_sdk", "go_toolchains")
register_toolchains("@go_toolchains//:all")
`

// Exercise the upstream SDK rule, including its patch helper and version
// detection, without depending on a 67 MiB download in the Nix sandbox.
func TestGoSDKDownload(t *testing.T) {
	dir := t.TempDir()
	const archive = "go1.27.4.linux-amd64.tar.gz"
	writeArchive(t, dir, "sdk.tar", map[string]string{
		"go/VERSION":                      "go1.27.4\ntime 2026-12-01T00:00:00Z\n",
		"go/lib/wasm/wasm_exec.js":        "globalThis.Go = class {};\n",
		"go/lib/time/zoneinfo.zip":        "",
		"go/bin/go":                       "",
		"go/bin/gofmt":                    "",
		"go/pkg/include/textflag.h":       "",
		"go/pkg/tool/linux_amd64/compile": "",
		"go/src/runtime/runtime.go":       "package runtime\n",
	})
	raw, err := os.ReadFile(filepath.Join(dir, "sdk.tar"))
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	var indexes, requests atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Host + r.URL.RequestURI() {
		case "go.dev/dl/?mode=json&include=all":
			if indexes.Add(1) == 1 {
				// The extension tolerates this failure. The repository
				// must retry the index before downloading the archive.
				fmt.Fprint(w, `{"error":"temporary proxy failure"}`)
				return
			}
			fmt.Fprintf(w, `[{"version":"go1.27.4","files":[{"kind":"archive","os":"linux","arch":"amd64","filename":%q,"sha256":"%x"}]}]`, archive, sha256.Sum256(data.Bytes()))
		case "dl.google.com/go/" + archive:
			if requests.Add(1) == 1 {
				w.Write([]byte("corrupt"))
				return
			}
			w.Write(data.Bytes())
		default:
			t.Errorf("unexpected download: %s%s", r.Host, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	transport := origin.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, origin.Listener.Addr().String())
	}
	defer transport.CloseIdleConnections()
	prev := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = prev }()

	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": "module(name=\"demo\")\n" + goSDKModule + `bazel_dep(name="bazel_skylib", version="1.9.2")
bazel_dep(name="supply-chain-go", version="0.0.7")`,
		"runtime.bzl": `WASM = Label("@go_sdk//:lib/wasm/wasm_exec.js")`,
		"BUILD": `load(":runtime.bzl", "WASM")
load("@go_sdk//:version.bzl", "MAJOR_VERSION", "MINOR_VERSION", "PATCH_VERSION")
genrule(name="version", srcs=[WASM], outs=["version.txt"],
        cmd="echo %s.%s.%s > $@ && cat $< >> $@" % (MAJOR_VERSION, MINOR_VERSION, PATCH_VERSION))`,
	})
	t.Chdir(dir)
	store := cache.Store{Dir: t.TempDir()}
	opts := build.Options{Command: "build", Strategy: "local", Cleanup: "immediate", Mode: "fastbuild", Jobs: 2}
	run := func() error {
		_, err := build.Run([]string{"//:version"}, store, opts)
		return err
	}
	t.Setenv("USE_BAZEL_VERSION", "")
	opts.DisableDownloads = true
	if err := run(); err == nil || !strings.Contains(err.Error(), "missing https://go.dev/dl/?mode=json&include=all; repository downloads disabled") || indexes.Load() != 0 {
		t.Fatalf("offline without SDK facts: %v, %d index requests", err, indexes.Load())
	}
	opts.DisableDownloads = false
	if err := run(); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch for "+archive) {
		t.Fatalf("corrupt SDK: %v", err)
	}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		// Reconstruct with only the verified release and cached index.
		if version != "" {
			opts.DisableDownloads = true
			if err := os.RemoveAll(filepath.Join(store.Dir, "repositories")); err != nil {
				t.Fatal(err)
			}
		}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile("fazel-bin/version.txt"); err != nil || string(got) != "1.27.4\nglobalThis.Go = class {};\n" || requests.Load() != 2 || indexes.Load() != 2 {
			t.Fatalf("version=%q: %q (%v), %d index and %d SDK requests", version, got, err, indexes.Load(), requests.Load())
		}
	}
}

// go_deps follows go.work to both modules and probes a sibling checksum
// file via path.dirname. Gazelle itself contributes another go.work.
func TestGazelleGoDeps(t *testing.T) {
	s := setup(t)
	const sum = "github.com/google/uuid v1.6.0 h1:NIvaJDMOsjHA8n1jAhLSgzrAzy1Hgr+hNrb57e+94F0=\n"
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `module(name="demo")
bazel_dep(name="gazelle", version="0.51.3")
bazel_dep(name="rules_go", version="0.65.0")
bazel_dep(name="rules_cc", version="0.2.30")
bazel_dep(name="rules_shell", version="0.10.0")
bazel_dep(name="bazel_skylib", version="1.9.2")
bazel_dep(name="package_metadata", version="0.0.7")
bazel_dep(name="platforms", version="1.1.0")
go_deps = use_extension("@gazelle//:extensions.bzl", "go_deps")
go_deps.from_file(go_work="//:go.work")
go_deps.config(go_env={"GOWORK":"off"})
use_repo(go_deps, "bazel_gazelle_go_repository_config", "com_github_google_uuid")`,
			"go.work":      "go 1.26.0\nuse (\n ./api\n ./tools\n)\n",
			"api/BUILD":    `exports_files(["go.mod", "go.sum"])`,
			"api/go.mod":   "module example.org/api\ngo 1.26.0\nrequire github.com/google/uuid v1.6.0\n",
			"api/go.sum":   sum,
			"tools/BUILD":  `exports_files(["go.mod"])`,
			"tools/go.mod": "module example.org/tools\ngo 1.26.0\n",
			"BUILD": `exports_files(["go.work"])
[genrule(name="copy_" + f, srcs=["@bazel_gazelle_go_repository_config//:" + f],
         outs=["metadata/" + f], cmd="cat $< > $@")
 for f in ["config.json", "go_env.bzl", "go_tools.bzl", "WORKSPACE"]]`,
		})
		return dir
	}
	p := project{name: "Gazelle go_deps", count: 4}
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		// Generated WORKSPACE entries contain version-specific canonical
		// names. Compare with each Bazel rather than rewriting its output.
		ref := checkout()
		shell := "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")
		if version == "" {
			// rules_go declares >=7.7.0; only run the Gazelle extension on 7.6.
			flags := []string{"--enable_bzlmod", "--check_bazel_compatibility=off",
				"--registry=file://" + os.Getenv("BAZEL_REGISTRY"), shell}
			for _, patches := range filepath.SplitList(os.Getenv("BAZEL_9_PATCHES")) {
				flags = append(flags, "--distdir="+patches)
			}
			s.bazel(t, ref, append(flags, "//:all")...)
		} else {
			run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", shell, "//:all")...)
		}
		want := p.products(t, filepath.Join(ref, "bazel-bin"))
		dir, local := checkout(), t.TempDir()
		check := func(hit bool, restored int) {
			t.Helper()
			st := s.build(t, dir, local, "--repository_disable_download", "//:all")
			if st.Hit != hit || st.Restored != restored || st.Executed+st.Restored != 4 {
				t.Fatalf("version=%q: %+v", version, st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
			t.Logf("version=%q: four Gazelle products match Bazel: %+v", version, st)
		}
		check(false, 0)
		check(true, 4)
		writeWorkspace(t, dir, map[string]string{"go.work.sum": sum})
		check(false, 4)
		check(true, 4)
	}
}

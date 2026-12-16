package integration_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fazel/internal/cache"
)

type project struct {
	name, src string
	targets   []string
	count     int
}

var upstreamProjects = []project{
	{"RE2 2022-06-01", "RE2_SRC", []string{"//:all"}, 82},
	// //:dictionary refers to a missing dictionary.bin in the release.
	// Select all five C/C++ targets explicitly, including the header library.
	{"Brotli 1.1.0", "BROTLI_SRC", []string{"//:brotli_inc", "//:brotlicommon", "//:brotlidec", "//:brotlienc", "//:brotli"}, 39},
	{"Flex 2.6.4", "FLEX_SRC", []string{"//:flex_lib"}, 22},
	flatbuffersProject,
	{"Bazel Skylib 1.4.2", "SKYLIB_SRC", []string{"//tests/expand_template:filled_template", "//tests/expand_template:test"}, 4},
	{"Bazel rule examples c511c5d", "EXAMPLES_SRC", []string{"//actions_write:hello", "//implicit_output:build_hash", "//predeclared_outputs:animal_hashes", "//shell_command:all"}, 8},
	{"Bazel runfiles 7.6.0", "BAZEL_SRC", []string{"//tools/cpp/runfiles:srcs_for_embedded_tools", "//tools/cpp/runfiles:runfiles"}, 5},
	{"rules_nodejs 6.3.3 fixture", "RULES_NODE_SRC", []string{"//packages/runfiles/test:_test_fixture.md.generated_file_suffix"}, 1},
	{"Bzlmod data c511c5d", "MODULE_DATA_SRC", []string{"//:all"}, 2},
	{"Bzlmod toolchain c511c5d", "MODULE_SHELL_SRC", []string{"//:get_sh_path"}, 1},
}

var flatbuffersProject = project{"FlatBuffers 1.11.0", "FLATBUFFERS_SRC",
	[]string{"//:flatc", "//:monster_test_cc_fbs_srcs", "//:monster_extra_cc_fbs_srcs"}, 50}

var registryProject = project{"RE2 2023-09-01 + Abseil + GoogleTest + Google Benchmark", "MODULE_RE2_SRC",
	[]string{"//:all"}, 220}

var ccAPIProject = project{"rules_cc 0.0.14", "CC_API_SRC", []string{"//examples/my_c_archive:main"}, 5}

var loggingProject = project{"Bzlmod glog + gflags b3cd192", "MODULE_LOGGING_SRC", []string{"//:main"}, 21}

var sqliteProject = project{"SQLite 3.49.1", "MODULE_SQLITE_SRC",
	[]string{"@sqlite3//:sqlite3", "@sqlite3//:shell", "@sqlite3//:sqlite3ext"}, 5}

var javaProject = project{"Bazel Java tutorial b3cd192", "MODULE_JAVA_SRC", []string{"//:all"}, 8}

var jsProject = project{"Aspect rules_js 2.2.0", "MODULE_JS_SRC", []string{"//:checks", "//:empty"}, 7}
var starlarkProject = project{"Bazel Starlark Java 7.6.0", "MODULE_STARLARK_SRC", []string{
	"//src/test/java/net/starlark/java/spelling:SpellCheckerTest",
	"//src/test/java/net/starlark/java/syntax:SyntaxTests",
	"//src/test/java/net/starlark/java/eval:EvalTests",
	"//src/test/java/net/starlark/java/eval:ScriptTest",
}, 124}

var extensionProjects = []project{
	{"Bzlmod package manager b3cd192", "MODULE_BOOKS_SRC", []string{"//:all"}, 1},
	{"Bzlmod development dependencies b3cd192", "MODULE_DEV_SRC", []string{"//:all"}, 1},
}

var generatorProject = project{"Bazel enum generator b3cd192", "MODULE_GENERATORS_SRC",
	[]string{"//generating_code:all", "//generating_code/gen:enum_maker"}, 7}

var providersProject = project{"Bazel provider rules b3cd192", "MODULE_GENERATORS_SRC",
	[]string{"//depsets:d", "//mandatory_provider:n", "//optional_provider:n"}, 4}

var runtimeProject = project{"Bazel executable and test rules b3cd192", "MODULE_GENERATORS_SRC",
	[]string{"//executable:bazel_haikus", "//test_rule:80columns", "//runfiles:e", "//runfiles:bin", "//expand_template:hello"}, 9}

var variablesProject = project{"Bazel Make variables b3cd192", "VARIABLES_SRC", []string{"//testapp:all"}, 10}

var transitionsProject = project{"Bazel configuration transitions b3cd192", "MODULE_TRANSITIONS_SRC", []string{
	"//cc_binary_selectable_copts:app_with_feature1", "//cc_binary_selectable_copts:app_with_feature2",
	"//cc_test:my-test", "//transition_on_native_flag:all", "//multi_arch_binary:foo",
	"//attaching_transitions_to_rules:tee", "//read_attr_in_transition:do-transition", "//read_attr_in_transition:dont-do-transition",
}, 11}

var filtersProject = project{"Bazel shell generators b3cd192", "MODULE_FILTERS_SRC",
	[]string{"//computed_dependencies:hash", "//computed_dependencies:hash_no_space", "//computed_dependencies:hash_no_comments", "//actions_run:sh"}, 9}

var wrappersProject = project{"Skylib native binaries and copies 1.4.2", "SKYLIB_SRC", []string{
	"//tests/native_binary:all", "//tests/copy_file:file_deps", "//tests/copy_file:copy_gen", "//tests/copy_file:copy_gen_symlink",
	"//tests/copy_file:bin_src", "//tests/copy_file:bin_gen", "//tests/copy_file:bin_src_symlink", "//tests/copy_file:bin_gen_symlink",
}, 27}

func (p project) expectedHits(warm bool) int {
	if !warm {
		return 0
	}
	if p.name == wrappersProject.name {
		return p.actions() - 6 // Skylib's six hard copies declare no-cache.
	}
	return p.actions()
}

func (p project) usesPython() bool {
	return p.name == generatorProject.name || p.name == providersProject.name || p.src == "MODULE_FANOUT_SRC"
}

func (p project) compareExec() bool {
	return p.usesPython() || p.name == pyToolProject.name || p.src == goGenerator.src || p.src == descriptorProject.src || p.src == flatbuffersProject.src || p.src == variablesProject.src || p.src == filtersProject.src || p.src == "EXEC_FIXTURE" || p.src == lintProject.src || p.name == javaToolProject.name || p.src == starlarkProject.src
}

func (p project) usesJava() bool {
	return p.src == javaProject.src || p.src == starlarkProject.src
}

func (p project) actions() int {
	if p.name == jammyProject.name {
		return 6 // package control, normalization, layer metadata, labels, manifest and tarball
	}
	if p.name == "BenchmarkGroupedOutputs" {
		return 5 // four three-output groups and the index
	}
	if p.name == otelProject.name {
		return 182 // Go bootstrap and stdlib, 176 imported libraries and the consumer
	}
	if p.name == goImageProject.name {
		return 21 // shared Go tools, two standard libraries, binaries and images, then the index and exports
	}
	if p.name == imageIndexProject.name {
		return 13 // five per platform, then index, tarball and layout
	}
	if p.name == pyImageProject.name {
		return 13 // launcher, venv, mapping and labels, then layer, manifest, tarball and layout
	}
	if p.name == hermeticImageProject.name {
		return 14 // hermetic runtime file list and digest, launcher, venv and image through tarball
	}
	if p.src == imageProject.src {
		// Shared labels file, two entrypoints, layers, manifests and tarballs.
		count := 9
		for _, target := range p.targets {
			if strings.HasSuffix(target, ":layout") {
				count++
			} else if strings.HasSuffix(target, ":app_image") {
				count += 4 // executable, repo mapping, layer and manifest
			} else if strings.HasSuffix(target, ":server") {
				count++ // second layer sharing the same executable
			}
		}
		return count
	}
	if p.src == goGenerator.src {
		return 9 // bootstrap, package list, two tool links, stdlib, two compiles, link, generator
	}
	if p.src == lintProject.src {
		return 8 // tool, two lint invocations and SARIF for each linter
	}
	if p.name == jsLayerProject.name {
		return 144 // 52 package trees, 79 links and 13 application and layer actions
	}
	if p.src == vitestProject.src || p.src == vitestSDKProject.src {
		return 149 // 52 package trees, 79 relative links, ten copies and eight launchers
	}
	if p.src == linkedProject.src {
		return 20 // eight package trees, ten links, tsc and Node
	}
	if p.src == cpsatProject.src {
		return 316 // 307 compiles, seven protoc invocations, zlib header copy and link
	}
	if p.src == glopProject.src {
		return 214 // 209 compiles, three protoc invocations, zlib header copy and link
	}
	if p.name == protoProject.name {
		return p.count - 48 // each protoc action produces a .pb.h and .pb.cc pair
	}
	if p.src == pyProtoProject.src {
		return p.count - 51 // protoc generates a Python module and stub together
	}
	if p.src == starlarkProject.src {
		if p.name == javaResources.name {
			return 80
		}
		return 76 // 23 Java actions, 29 native objects, ijar and 23 interface JARs
	}
	if p.src == javaProject.src {
		return 4 // compile and run DumpPlatformClassPath, JavaBuilder, launcher
	}
	if p.name == generatorProject.name || p.src == "BAZEL_SRC" || p.src == variablesProject.src {
		return p.count - 1 // two generated sources share one action
	}
	return p.count
}

func (p project) usesVenv() bool {
	return p.src == venvProject.src || p.src == ruffProject.src
}

// These projects generate metadata with Starlark writes and run one
// cacheable checksum command in the five-state comparison.
func (p project) metadataBenchmark() bool {
	return p.src == "MODULE_LICENSE_SRC" || p.src == "MODULE_ANDROID_SRC"
}

func (p project) buildArgs() []string {
	if p.name == javaResources.name {
		return append([]string{"--jobs=8"}, p.targets...)
	}
	if p.src == "EXAMPLES_SRC" || p.name == runtimeProject.name || p.src == transitionsProject.src {
		return append([]string{"--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}, p.targets...)
	}
	if p.src == modernConversionProject.src {
		return append([]string{"--jobs=8", "--repository_disable_download", "--features=-supports_start_end_lib"}, p.targets...)
	}
	if p.src == descriptorProject.src || p.src == pyProtoProject.src {
		// Protobuf's compiler validation uses grep in run_shell.
		return append([]string{"--jobs=8", "--repository_disable_download", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}, p.targets...)
	}
	if p.src == ccAPIProject.src || p.src == goGenerator.src || p.src == imageProject.src || p.src == jammyProject.src || p.src == lintProject.src || p.usesVenv() || p.name == jsLayerProject.name || p.metadataBenchmark() {
		return append([]string{"--jobs=8", "--repository_disable_download"}, p.targets...)
	}
	if p.src == conversionProject.src {
		return append([]string{"--jobs=8", "--features=-supports_start_end_lib"}, p.targets...)
	}
	if p.name == tarProject.name {
		return append([]string{"--repository_disable_download"}, p.targets...)
	}
	if p.src == glopProject.src || p.src == cpsatProject.src {
		return append([]string{"--cxxopt=-std=c++17", "--cxxopt=-Wno-sign-compare"}, p.targets...)
	}
	if p.src == registryProject.src {
		// Abseil 20230802.0 uses uintptr_t without including cstdint on GCC 16.
		return append([]string{"--cxxopt=-include", "--cxxopt=cstdint"}, p.targets...)
	}
	return p.targets
}

func (p project) bazelTargets() []string {
	args := []string{"--dynamic_mode=off"}
	if p.usesPython() {
		// Select the pinned local interpreter instead of downloading Python.
		args = append(args, "--extra_toolchains=@bazel_tools//tools/python:autodetecting_toolchain",
			"--noincompatible_use_python_toolchains", "--python_path="+os.Getenv("FAZEL_PYTHON"))
	}
	if strings.HasPrefix(p.src, "MODULE_") {
		args = append(args, moduleFlags()...)
	}
	if p.src == sqliteProject.src {
		args = append(args, "--distdir="+filepath.Join(os.Getenv("BAZEL_REGISTRY"), "modules/sqlite3/3.49.1/overlay"))
	}
	if p.src == jsProject.src {
		for _, mod := range []string{"aspect_rules_js/2.2.0", "aspect_bazel_lib/2.8.1", "rules_nodejs/6.3.0"} {
			args = append(args, "--distdir="+filepath.Join(os.Getenv("BAZEL_REGISTRY"), "modules", mod, "patches"))
		}
	}
	if p.src == glopProject.src || p.src == cpsatProject.src {
		for _, mod := range []string{"rules_python/0.33.2", "rules_proto/6.0.0-rc1", "apple_support/1.15.1", "zlib/1.3.1.bcr.3"} {
			args = append(args, "--distdir="+filepath.Join(os.Getenv("BAZEL_REGISTRY"), "modules", mod, "patches"))
		}
	}
	if p.usesJava() {
		args = append(args, "--repo_env=JAVA_HOME="+os.Getenv("FAZEL_JAVA_HOME"),
			"--java_runtime_version=local_jdk", "--tool_java_runtime_version=local_jdk",
			"--java_language_version=17", "--tool_java_language_version=17",
			"--distdir="+filepath.Join(os.Getenv("BAZEL_REGISTRY"), "modules/abseil-cpp/20230802.1/patches"))
	}
	return append(args, p.buildArgs()...)
}

func moduleFlags() []string {
	registry := os.Getenv("BAZEL_REGISTRY")
	args := []string{"--enable_bzlmod", "--registry=file://" + registry}
	// The registry uses the same patch basename for different rule sets.
	for _, mod := range []string{"bazel_features/1.11.0", "rules_python/0.22.1", "rules_cc/0.0.9",
		"rules_python/0.25.0", "rules_foreign_cc/0.9.0", "abseil-cpp/20230802.0", "googletest/1.14.0",
		"glog/0.5.0", "gflags/2.2.2", "google_benchmark/1.8.2"} {
		args = append(args, "--distdir="+filepath.Join(registry, "modules", mod, "patches"))
	}
	return args
}

func (p project) checkout(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	if p.name == tarProject.name {
		tarCheckout(t, dir)
		return dir
	}
	if p.src == "MODULE_BOOKS_SRC" || p.src == "MODULE_DEV_SRC" {
		// Preserve the sibling local_path_override used by both root modules.
		tools := os.Getenv("LIBRARIAN_SRC")
		if tools == "" {
			tools = filepath.Join(filepath.Dir(os.Getenv(p.src)), "utils/librarian")
		}
		if err := os.CopyFS(filepath.Join(dir, "utils/librarian"), os.DirFS(tools)); err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(dir, "workspace")
	}
	if err := os.CopyFS(dir, os.DirFS(os.Getenv(p.src))); err != nil {
		t.Fatalf("copy %s (run inside nix develop): %v", p.src, err)
	}
	if p.name == pyToolProject.name {
		editArchiveSource(t, filepath.Join(dir, "MODULE.bazel"), `"//:lang_toolchain",`, `"//:lang_toolchain", "//:nix_python",`)
	}
	if p.name == jsLayerProject.name {
		jsLayerCheckout(t, dir)
	}
	return dir
}

// Include compiler objects even when they are folded into a library or binary.
// Exclude virtual include trees, link parameters and workspace-specific runfiles.
type fingerprint struct {
	hash [32]byte
	exec os.FileMode
	link string
}

func (p project) products(t testing.TB, root string) map[string]fingerprint {
	t.Helper()
	return p.productsWithCache(t, root, "")
}

func (p project) productsWithCache(t testing.TB, root, local string) map[string]fingerprint {
	t.Helper()
	workspace := filepath.Dir(root)
	files := p.scan(t, root, workspace)
	if p.compareExec() || p.src == transitionsProject.src || p.name == imageIndexProject.name {
		// Keep complete configuration names, including option fingerprints.
		// Bazel's bin symlink points into bazel-out/<target config>/bin.
		out := filepath.Join(filepath.Dir(root), "fazel-out")
		var repos string
		if filepath.Base(root) != "fazel-bin" {
			real, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			out = filepath.Dir(filepath.Dir(real))
			repos = filepath.Join(out, "../../..", "external")
		} else if local != "" {
			repos = filepath.Join(local, "repositories")
		}
		pattern, count := "*-exec*", 1 // Bazel 9 omits the default host suffix.
		if p.src == transitionsProject.src {
			pattern, count = "*-ST-*", 3
		} else if p.name == imageIndexProject.name {
			pattern, count = "*-ST-*", 2
		} else if p.name == goImageProject.name {
			// Two images, two Go configurations and two execution configurations.
			pattern, count = "*-*-*", 6
		}
		dirs, err := filepath.Glob(filepath.Join(out, pattern, "bin"))
		if err != nil || len(dirs) != count {
			t.Fatalf("%s: expected %d configured trees, got %v: %v", p.name, count, dirs, err)
		}
		for _, dir := range dirs {
			config := filepath.Base(filepath.Dir(dir))
			for name, product := range p.scanWithRepositories(t, dir, workspace, repos) {
				files[filepath.Join("bazel-out", config, "bin", name)] = product
			}
		}
	}
	if len(files) != p.count {
		t.Fatalf("%s: got %d artifacts, want %d: %v", p.name, len(files), p.count, files)
	}
	return files
}

func (p project) scan(t testing.TB, root, workspace string) map[string]fingerprint {
	return p.scanWithRepositories(t, root, workspace, "")
}

func (p project) scanWithRepositories(t testing.TB, root, workspace, repositories string) map[string]fingerprint {
	t.Helper()
	files := map[string]fingerprint{}
	// Image layers can include a binary's repository mapping.
	compareMapping := p.src == imageProject.src || p.name == goImageProject.name || p.name == otelProject.name || p.name == jsLayerProject.name
	err := fs.WalkDir(os.DirFS(root), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if strings.HasPrefix(name, "node_modules/") || strings.Contains(name, "/node_modules/") ||
				(p.src == imageProject.src || p.name == goImageProject.name) && strings.Contains(name, "/image_oci_layout") ||
				p.src == goGenerator.src && (strings.HasPrefix(name, "external/rules_go+/stdlib_/pkg") || strings.HasSuffix(name, ".a.cgo")) {
				// Bazel makes tree artifacts read-only, including nested
				// directories. Let TempDir remove them after comparison.
				dir := filepath.Join(root, name)
				t.Cleanup(func() { os.Chmod(dir, 0755) })
				return nil
			}
			if p.usesJava() && name == "external/rules_java~/toolchains/platformclasspath_classes" {
				// Bazel protects this tree artifact even from TempDir cleanup.
				dir, err := filepath.EvalSymlinks(filepath.Join(root, name))
				if err != nil {
					return err
				}
				t.Cleanup(func() { os.Chmod(dir, 0755) })
			}
			if p.usesJava() && entry.Name() == "_javac" {
				// JavaBuilder's scratch directory is absent on Bazel disk hits.
				// Compare the complete JAR containing those classes instead.
				return fs.SkipDir
			}
			if entry.Name() == "_solib_k8" && p.name != ccVariantsProject.name || entry.Name() == "_virtual_includes" {
				return fs.SkipDir
			}
			if strings.HasSuffix(name, ".runfiles") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, ".d") && strings.Contains("/"+name, "/_objs/") {
			return nil // Bazel's compiler dependency manifests
		}
		if strings.HasSuffix(name, ".params") || strings.HasSuffix(name, ".runfiles_manifest") || !compareMapping && strings.HasSuffix(name, ".repo_mapping") {
			return nil
		}
		full := filepath.Join(root, name)
		var link string
		info, err := entry.Info()
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(full)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(target) {
				// Unresolved links preserve the exact relative spelling.
				// The linked tree's members are fingerprinted separately.
				files[name] = fingerprint{link: "relative:" + target, exec: info.Mode() & 0111}
				return nil
			}
			if target == os.Getenv("FAZEL_PYTHON") {
				// rules_python embeds the pinned interpreter_path verbatim.
				files[name] = fingerprint{link: "absolute:" + target, exec: info.Mode() & 0111}
				return nil
			}
			// Normalize the two different absolute roots, preserving both
			// the destination path and whether it is a source or an output.
			bin, err := filepath.EvalSymlinks(root)
			if err != nil {
				return err
			}
			if rel, err := filepath.Rel(bin, target); err == nil && filepath.IsLocal(rel) {
				link = "output:" + rel
			} else if rel, err := filepath.Rel(filepath.Dir(filepath.Dir(bin)), target); p.name == goImageProject.name && err == nil && filepath.IsLocal(rel) {
				// rules_go resets the configuration of its builder and pack tools.
				link = "configured:" + rel
			} else if rel, err := filepath.Rel(workspace, target); err == nil && filepath.IsLocal(rel) {
				link = "source:" + rel
			} else if repositories != "" {
				// Bazel names external trees by canonical repository name,
				// Fazel by recipe digest. Compare the exact repository-relative
				// destination as well as the resolved file's bytes and mode.
				rel, err := filepath.Rel(repositories, target)
				_, member, ok := strings.Cut(rel, "/")
				if err != nil || !filepath.IsLocal(rel) || !ok {
					t.Fatalf("%s links outside the repository cache: %s", name, target)
				}
				link = "repository:" + member
			} else {
				t.Fatalf("%s links outside the checkout and output tree: %s", name, target)
			}
			info, err = os.Stat(full)
			if err != nil {
				return err
			}
		}
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s: expected regular file: %v", name, err)
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		files[name] = fingerprint{[32]byte(h.Sum(nil)), info.Mode() & 0111, link}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func compareProducts(t testing.TB, want, got map[string]fingerprint) {
	t.Helper()
	for file, ref := range want {
		if actual, ok := got[file]; !ok || actual != ref {
			t.Fatalf("%s differs: want %x mode %03o link %q, got %x mode %03o link %q", file, ref.hash, ref.exec, ref.link, actual.hash, actual.exec, actual.link)
		}
	}
}

func TestCompilationModes(t *testing.T) {
	s := setup(t)
	cache := t.TempDir()
	files := map[string]string{
		"WORKSPACE": `workspace(name = "demo")`,
		"BUILD": `cc_library(name="math", srcs=["math.cc"])
cc_binary(name="app", srcs=["main.cc"], deps=[":math"])
genrule(name="paths", outs=["paths.txt"], cmd="echo $(BINDIR) $(@D) $@ > $@")`,
		"math.cc": `int square(int n) { return n*n; }`,
		"main.cc": `int square(int); int main() { return square(3) != 9; }`,
	}
	dir := t.TempDir()
	writeWorkspace(t, dir, files)
	// The second build must not expose opt's separate non-PIC objects.
	for _, mode := range []string{"opt", "dbg"} {
		t.Run(mode, func(t *testing.T) {
			p := project{name: mode, count: 6}
			if mode == "opt" {
				p.count += 2 // separate PIC object and archive
			}
			ref := t.TempDir()
			writeWorkspace(t, ref, files)
			root := s.bazel(t, ref, "--dynamic_mode=off", "-c", mode, "//:all")
			s.build(t, dir, cache, "-c", mode, "//:all")
			compareProducts(t, p.products(t, root), p.products(t, filepath.Join(dir, "fazel-bin")))
		})
	}
}

func TestUpstream(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "7.6.0")
	t.Setenv("MY_SHELL_BIN_PATH", os.Getenv("BAZEL_SH"))
	projects := append(slices.Clone(upstreamProjects), conversionProject, ccAPIProject, registryProject, generatorProject, providersProject, loggingProject, runtimeProject, variablesProject, filtersProject, wrappersProject, sqliteProject, transitionsProject, jsProject, javaProject, starlarkProject, protoProject, glopProject, cpsatProject)
	for _, p := range append(projects, extensionProjects...) {
		t.Run(p.name, func(t *testing.T) {
			oracle := p.checkout(t)
			ref := s.bazel(t, oracle, p.bazelTargets()...)
			want := p.products(t, filepath.Join(oracle, "bazel-bin"))
			cacheDir := t.TempDir()
			for _, warm := range []bool{false, true} {
				dir := p.checkout(t)
				st := s.build(t, dir, cacheDir, p.buildArgs()...)
				if st.Hit != warm || st.Restored+st.Executed != p.actions() || st.Restored != p.expectedHits(warm) {
					t.Fatalf("warm=%v: %+v", warm, st)
				}
				compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
				t.Logf("%d artifacts match Bazel; executed=%d restored=%d", len(want), st.Executed, st.Restored)
				if !warm {
					continue
				}
				switch p.src {
				case ccAPIProject.src:
					run(t, dir, filepath.Join(dir, "fazel-bin/examples/my_c_archive/main"))
					// Change both the Starlark compile flags and the native
					// library representation without changing the checkout.
					p.targets = append(slices.Clone(p.targets), "//examples/my_c_compile:foo", "//examples/write_cc_toolchain_cpu:write_me_the_cpu")
					p.count += 3 // standalone object, toolchain CPU and libbar.a
					args := []string{"-c", "opt", "--features=-default_compile_flags", "--features=-supports_start_end_lib"}
					root := s.bazel(t, oracle, append(args, p.bazelTargets()...)...)
					st = s.build(t, dir, cacheDir, append(args, p.buildArgs()...)...)
					if st.Hit || st.Executed != p.count {
						t.Fatalf("unexpected optimized archive build: %+v", st)
					}
					compareProducts(t, p.products(t, root), p.products(t, filepath.Join(dir, "fazel-bin")))
					run(t, dir, filepath.Join(dir, "fazel-bin/examples/my_c_archive/main"))
					t.Logf("%d products match Bazel after switching to opt and static archives", p.count)
				case conversionProject.src:
					checkConversion(t, ref)
					checkConversion(t, filepath.Join(dir, "fazel-bin"))
					s.checkConversionCache(t, cacheDir, want)
				case jsProject.src:
					var want []byte
					for i, name := range []string{"checks", "empty"} {
						launcher := filepath.Join(ref, name+"_", name)
						want = append(want, run(t, launcher+".runfiles/_main", launcher, []string{"42", "0"}[i])...)
					}
					got := run(t, dir, s.binary, append([]string{"test", "--cache-dir", cacheDir}, p.targets...)...)
					if string(want) != "total: 42\ntotal: 0\n" || !bytes.Equal(got, want) {
						t.Fatalf("js_test: Bazel %q, Fazel %q", want, got)
					}
				case cpsatProject.src:
					checkCPSAT(t, ref, false)
					checkCPSAT(t, filepath.Join(dir, "fazel-bin"), false)
					t.Log("CP-SAT optimum 8 at x = 2, y = 1; infeasible model rejected")
				case glopProject.src:
					checkGlop(t, oracle, ref, false)
					checkGlop(t, dir, filepath.Join(dir, "fazel-bin"), false)
					t.Log("GLOP optimum 4 at x = 1, y = 1")
				case "MODULE_ORTOOLS_SRC":
					run(t, oracle, filepath.Join(ref, "roundtrip"))
					run(t, dir, filepath.Join(dir, "fazel-bin/roundtrip"))
					t.Log("MathOpt SolveRequest round trip passed")
				case "MODULE_STARLARK_SRC":
					got := run(t, dir, s.binary, append([]string{"test", "--cache-dir", cacheDir}, p.targets...)...)
					for _, suite := range []string{"OK (4 tests)", "OK (232 tests)", "OK (372 tests)"} {
						if !bytes.Contains(got, []byte(suite)) {
							t.Fatalf("missing %s in JUnit output: %s", suite, got)
						}
					}
					t.Log("608 JUnit tests and ScriptTest passed")
					edited := p.checkout(t)
					editJUnit(t, edited)
					st := s.build(t, edited, cacheDir, p.targets...)
					if !st.Hit || st.Executed != 1 || st.Restored != p.actions()-1 {
						t.Fatalf("only JUnit interface extraction should rerun: %+v", st)
					}
					compareProducts(t, want, p.products(t, filepath.Join(edited, "fazel-bin")))
					out := run(t, edited, s.binary, "test", "--cache-dir", cacheDir, p.targets[0])
					if !bytes.Contains(out, []byte("Took: ")) {
						t.Fatalf("test did not run with the edited JUnit JAR: %s", out)
					}
					t.Logf("JUnit edit: all %d products unchanged, %d hits, new message at runtime", len(want), st.Restored)
				case "MODULE_JAVA_SRC":
					want := run(t, oracle, filepath.Join(ref, "ProjectRunner"))
					got := run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "//:ProjectRunner")
					if !bytes.Equal(want, got) || string(got) != "Hi!\n" {
						t.Fatalf("ProjectRunner: Bazel %q, Fazel %q", want, got)
					}
				case "MODULE_TRANSITIONS_SRC":
					for _, name := range []string{"app_with_feature1", "app_with_feature2"} {
						want := run(t, oracle, filepath.Join(ref, "cc_binary_selectable_copts", name))
						got := run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "--shell_executable="+os.Getenv("EXAMPLES_SHELL"), "//cc_binary_selectable_copts:"+name)
						if !bytes.Equal(want, got) {
							t.Fatalf("%s: Bazel %q, Fazel %q", name, want, got)
						}
					}
					got := run(t, dir, s.binary, "test", "--cache-dir", cacheDir, "--shell_executable="+os.Getenv("EXAMPLES_SHELL"), "//cc_test:my-test")
					if !bytes.Contains(got, []byte("MYTEST ARGV[1]: x\nMYTEST ARGV[2]: y\nMYTEST ARGV[3]: z\nMYTEST ARGV[4]: new arg\n")) || bytes.Contains(got, []byte("ARGV[5]")) {
						t.Fatalf("unexpected transitioned test arguments: %s", got)
					}
					for target, reason := range map[string]string{
						"//read_attr_in_transition:will-break":                     "do_transition",
						"//cc_binary_selectable_copts:app_forgets_to_set_features": "You must explicitly set which features you want!",
					} {
						cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir", cacheDir, target)
						cmd.Dir = dir
						if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(reason)) {
							t.Fatalf("%s: expected failure mentioning %q: %v %s", target, reason, err, log)
						}
					}
				case "MODULE_FILTERS_SRC":
					// Change just the source, leaving the shell tools cached.
					// Both links must be staged in the new execution tree.
					other := p.checkout(t)
					for _, workspace := range []string{dir, other} {
						writeWorkspace(t, workspace, map[string]string{
							"computed_dependencies/hello.txt": "new content\n# note\n",
						})
					}
					s.bazel(t, other, p.bazelTargets()...)
					want := p.products(t, filepath.Join(other, "bazel-bin"))
					st := s.build(t, dir, cacheDir, p.targets...)
					if !st.Hit || st.Executed != 5 || st.Restored != 4 {
						t.Fatalf("expected only the two filters and three hashes to rebuild: %+v", st)
					}
					compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
					s.build(t, dir, cacheDir, append([]string{"--spawn_strategy=isolated"}, p.targets...)...)
					compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
				case "MODULE_LOGGING_SRC":
					run(t, dir, filepath.Join(dir, "fazel-bin", "main"))
				case "MODULE_SQLITE_SRC":
					const query = "CREATE TABLE t(x); INSERT INTO t VALUES(17),(25); SELECT sum(x) FROM t;"
					got := run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "@sqlite3//:shell", "--", ":memory:", query)
					if string(got) != "42\n" {
						t.Fatalf("unexpected SQLite result: %q", got)
					}
				case "MODULE_GENERATORS_SRC":
					if p.name == runtimeProject.name {
						s.checkRulePrograms(t, dir, ref, cacheDir)
						continue
					}
					if p.name == providersProject.name {
						// a_impl.foo reaches d via both b and c. A source change
						// should invalidate only the consuming Python action.
						other := p.checkout(t)
						for _, ws := range []string{dir, other} {
							writeWorkspace(t, ws, map[string]string{"depsets/a_impl.foo": "updated\n"})
						}
						ref := s.bazel(t, other, p.bazelTargets()...)
						st := s.build(t, dir, cacheDir, p.targets...)
						if !st.Hit || st.Executed != 1 || st.Restored != 3 {
							t.Fatalf("unexpected rebuild after transitive edit: %+v", st)
						}
						compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(dir, "fazel-bin")))
						continue
					}
					for _, name := range []string{"p_maybe", "c_maybe"} {
						want := run(t, dir, filepath.Join(ref, "generating_code", name))
						got := run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "//generating_code:"+name)
						if len(want) == 0 || !bytes.Equal(want, got) {
							t.Fatalf("%s: Bazel %q, Fazel %q", name, want, got)
						}
					}
					// A py_binary launcher has identical bytes after its source
					// changes. The action must also track the tool's runfiles.
					const src = "generating_code/gen/enum_maker.py"
					data, err := os.ReadFile(filepath.Join(dir, src))
					if err != nil {
						t.Fatal(err)
					}
					edited := strings.ReplaceAll(string(data), "at = 0", "at = 10")
					other := p.checkout(t)
					for _, workspace := range []string{dir, other} {
						writeWorkspace(t, workspace, map[string]string{src: edited})
					}
					changed := s.bazel(t, other, p.bazelTargets()...)
					st := s.build(t, dir, cacheDir, p.targets...)
					if !st.Hit || st.Executed != 3 || st.Restored != 3 {
						t.Fatalf("expected generation, compilation and linking after tool edit: %+v", st)
					}
					compareProducts(t, p.products(t, changed), p.products(t, filepath.Join(dir, "fazel-bin")))
				case "MODULE_RE2_SRC":
					run(t, dir, s.binary, "test", "--cache-dir", cacheDir, "--cxxopt=-include", "--cxxopt=cstdint", "//:re2_test")
				case "MODULE_SHELL_SRC":
					t.Setenv("MY_SHELL_BIN_PATH", "/other/shell")
					ref := s.bazel(t, p.checkout(t), p.bazelTargets()...)
					st := s.build(t, dir, cacheDir, p.targets...)
					if st.Hit || st.Executed != 1 {
						t.Fatalf("stale toolchain after repository environment changed: %+v", st)
					}
					compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(dir, "fazel-bin")))
				case "MODULE_DATA_SRC":
					dist := t.TempDir()
					writeWorkspace(t, dist, map[string]string{"emojis.csv": "corrupted\n"})
					if err := os.Symlink(filepath.Join(os.Getenv("BAZEL_DISTDIR"), "world-cities.csv"), filepath.Join(dist, "world-cities.csv")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("BAZEL_DISTDIR", dist)
					cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cacheDir, "//:all")
					cmd.Dir = dir
					if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("SHA-256 mismatch")) {
						t.Fatalf("expected corrupt download rejection: %v %s", err, log)
					}
				case "EXAMPLES_SRC":
					// Request one non-default output and one already built by
					// the full rule. Neither should pull in sibling actions.
					p.targets = []string{"//implicit_output:build_hash.md5", "//predeclared_outputs:dog.md5"}
					p.count = 2
					selected := p.checkout(t)
					ref := s.bazel(t, p.checkout(t), p.bazelTargets()...)
					st := s.build(t, selected, cacheDir, p.buildArgs()...)
					if st.Restored != 1 || st.Executed != 1 {
						t.Fatalf("selecting custom rule outputs: %+v", st)
					}
					compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(selected, "fazel-bin")))
				case "SKYLIB_SRC":
					if p.name == wrappersProject.name {
						// The upstream tests validate the exact argv, direct data
						// dependencies and runfiles inherited from the wrapped binary.
						run(t, dir, s.binary, "test", "--cache-dir", cacheDir, "//tests/native_binary:all")
						run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "//tests/native_binary:args_bin")
						continue
					}
					run(t, dir, s.binary, "test", "--cache-dir", cacheDir, "//tests/expand_template:test")
				case "RE2_SRC":
					log := run(t, dir, s.binary, "test", "--cache-dir", cacheDir, "//:re2_test")
					if !strings.HasSuffix(strings.TrimSpace(string(log)), "PASS") {
						t.Fatalf("RE2 failed: %s", log)
					}
				case "BROTLI_SRC":
					encoded := run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "//:brotli", "--", "-c", filepath.Join(dir, "LICENSE"))
					expected := run(t, dir, filepath.Join(ref, "brotli"), "-c", "LICENSE")
					if !bytes.Equal(encoded, expected) || len(encoded) == 0 {
						t.Fatal("compressed output differs")
					}
				}
			}
		})
	}
}

var vitestProject = func() project {
	p := project{name: "rules_js 3.6.1 + Vitest 3.2.6", src: "MODULE_VITEST_SRC", count: 819}
	for i := range 8 {
		p.targets = append(p.targets, fmt.Sprintf("//:vitest_%d", i))
	}
	return p
}()

var vitestSDKProject = project{"rules_js 3.6.1 + Vitest 3.2.6 + Node SDK", "MODULE_VITEST_SDK_SRC", vitestProject.targets, vitestProject.count}
var npmProject = project{"rules_js npm_import + Vitest 3.2.6", "MODULE_NPM_SRC", []string{"//:all"}, 103}
var pnpmProject = project{"rules_js 3.6.1 workspace lock", "MODULE_PNPM_SRC", []string{"//:all"}, 8}
var linksProject = project{"rules_js 3.6.1 workspace link targets", "MODULE_LINKS_SRC", []string{"//:all"}, 9}
var linkedProject = project{"rules_js 3.6.1 linked TypeScript", "MODULE_NODE_MODULES_SRC", []string{"//:report"}, 323}

func (p project) translatesLock() bool {
	return p.src == pnpmProject.src || p.src == linksProject.src || p.src == linkedProject.src
}

func (p project) editedLock() (project, int) {
	if p.src == linkedProject.src {
		p.count = 314 // TypeScript 5.6.3 ships nine fewer files
		return p, 3   // extraction, root link and tsc; emitted JS is identical
	}
	return p, 2
}

// rules_python's flag_alias and Protobuf 36.2 require a newer oracle.
func bazel9Args(root, command string, flags ...string) []string {
	args := append(bazelStartup(root), "--batch", command, "--spawn_strategy=local",
		"--override_repository=bazel_tools="+os.Getenv("FAZEL_BAZEL_TOOLS_9"),
		"--registry=file://"+os.Getenv("BAZEL_REGISTRY"), "--distdir="+os.Getenv("BAZEL_DISTDIR"),
		"--repository_disable_download", "--action_env=PATH="+os.Getenv("FAZEL_TOOL_PATH"))
	for _, patches := range filepath.SplitList(os.Getenv("BAZEL_9_PATCHES")) {
		args = append(args, "--distdir="+patches)
	}
	return append(args, flags...)
}

func TestVitest(t *testing.T) {
	checkRulesJS(t, vitestProject, "test")
}

const lintModules = `bazel_dep(name = "aspect_rules_lint", version = "2.9.1")
bazel_dep(name = "aspect_tools_telemetry", version = "0.5.2")
bazel_dep(name = "rules_multitool", version = "1.11.1")
bazel_dep(name = "buildifier_prebuilt", version = "10.3.0.1")
`

// Visit Gazelle's recursive Rust pattern, the SARIF parser and rules_go
// before the Node and copy_directory toolchains match.
func registerGazelle(t testing.TB, dir string, locked bool) {
	t.Helper()
	module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	deps := `bazel_dep(name = "aspect_gazelle_js", version = "2.0.0")
` + lintModules + `bazel_dep(name = "rules_go", version = "0.65.0", repo_name = "io_bazel_rules_go")
bazel_dep(name = "llvm", version = "0.8.27")
bazel_dep(name = "rules_cc", version = "0.2.30")
bazel_dep(name = "rules_shell", version = "0.10.0")
`
	writeWorkspace(t, dir, map[string]string{"MODULE.bazel": strings.Replace(string(module), "bazel_dep(", deps+"bazel_dep(", 1)})
	if !locked {
		return
	}
	// Bazel's offline downloader requires facts for the upstream .xz
	// distributions. Obtain them from the Nix-pinned release manifest.
	const url = "https://github.com/hermeticbuild/rust-redist/releases/download/1.97.1/manifest.json"
	data, err := os.ReadFile(filepath.Join(os.Getenv("BAZEL_DISTDIR"), fmt.Sprintf("metadata-%x", sha256.Sum256([]byte(url)))))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Archives map[string]struct {
			SHA256 string `json:"source_sha256"`
		}
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	facts := map[string]string{}
	for name, archive := range manifest.Archives {
		facts[strings.TrimSuffix(name, ".zst")+".xz"] = archive.SHA256
	}
	raw, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{"MODULE.bazel.lock": `{"lockFileVersion":28,"registryFileHashes":{},"selectedYankedVersions":{},"moduleExtensions":{},"factsVersions":{},"facts":{"@@rules_rs+//rs/toolchains:module_extension.bzl%toolchains":` + string(raw) + `}}`})
}

// Use the executable generated from the package's bin entry, including
// the native binding loaded by Node in the launcher's runfiles.
func TestOxfmt(t *testing.T) {
	s := setup(t)
	p := vitestProject
	checkout := func() string {
		dir := p.checkout(t)
		for _, f := range []string{"pnpm-lock.yaml", "package.json"} {
			data, err := os.ReadFile(filepath.Join("oxfmt", f))
			if err != nil {
				t.Fatal(err)
			}
			writeWorkspace(t, dir, map[string]string{f: string(data)})
		}
		writeWorkspace(t, dir, map[string]string{
			"BUILD": `load("@npm//:defs.bzl", "npm_link_all_packages")
load("@npm//:oxfmt/package_json.bzl", "bin")
exports_files(["bash.patch", "pnpm-lock.yaml", "pnpm-workspace.yaml", "package.json"])
npm_link_all_packages()
bin.oxfmt_binary(
    name = "format",
    data = [":node_modules/oxfmt"],
    env = {"STATUS_PATHS": "$(VERSION_FILE) $(INFO_FILE)"},
    fixed_args = ["--write"],
)`,
			"sample.js": "const values=[1,2,3]\n",
		})
		return dir
	}
	ref := checkout()
	registerGazelle(t, ref, true)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "run", "//:format", "--", filepath.Join(ref, "sample.js"))...)
	want, err := os.ReadFile(filepath.Join(ref, "sample.js"))
	if err != nil || string(want) != "const values = [1, 2, 3];\n" {
		t.Fatalf("Bazel oxfmt: %q: %v", want, err)
	}
	products := p.scan(t, filepath.Join(ref, "bazel-bin"), ref)
	local := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		for _, worker := range []string{local, t.TempDir()} {
			dir := checkout()
			registerGazelle(t, dir, false)
			file := filepath.Join(dir, "sample.js")
			log := run(t, dir, s.binary, "run", "--stats", "--repository_disable_download",
				"--cache-dir="+worker, "--remote-cache="+remote.URL, "//:format", "--", file)
			log = bytes.TrimSpace(log)
			var st stats
			err := json.Unmarshal(log[bytes.LastIndexByte(log, '\n')+1:], &st)
			if err != nil || st.Hit != (worker != local) || st.Hit && (st.Executed != 0 || st.Evaluations != 0 || st.Restored != 9) {
				t.Fatalf("oxfmt: %s: %v", log, err)
			}
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("Fazel oxfmt: %q: %v", got, err)
			}
			if version != "" {
				got := p.scan(t, filepath.Join(dir, "fazel-bin"), dir)
				compareProducts(t, products, got)
				compareProducts(t, got, products)
			}
			t.Logf("version=%q: %+v", version, st)
		}
	}
}

// A patched dependency takes a different rules_js path: npm translates
// labels relative to the lockfile, patches the expanded repository and
// uses the copy_directory toolchain instead of extracting a tarball.
func patchedViteFixture(t testing.TB) func() string {
	p := vitestProject
	t.Setenv("ASPECT_TOOLS_TELEMETRY_ENDPOINT", "")
	t.Setenv("DO_NOT_TRACK", "1")
	// Resolve the same generated config_setting used by ts_project. The
	// rules_ts extension watches the version file and templates a BUILD
	// over the SHA-512-pinned TypeScript archive and its native packages.
	const ts = `
bazel_dep(name = "bazel_skylib", version = "1.9.2")
register_toolchains("@bazel_skylib//toolchains/unittest:all")
bazel_dep(name = "rules_venv", version = "0.40.0")
glibc = use_extension("@llvm//runtimes/glibc/extension:glibc.bzl", "glibc")
use_repo(glibc, "glibc")
register_toolchains("@glibc//:all")
register_toolchains("@llvm//toolchain:all", "//tools/python:pytest_toolchain", "//tools/arduino:toolchain")
bazel_dep(name = "aspect_rules_ts", version = "3.9.2", dev_dependency = True)
ts = use_extension("@aspect_rules_ts//ts:extensions.bzl", "ext", dev_dependency = True)
ts.deps(ts_version_from = "//:ts-version.json")
use_repo(ts, "npm_typescript")
`
	return func() string {
		dir := p.checkout(t)
		read := func(name string) string {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		writeWorkspace(t, dir, map[string]string{
			"3rdparty/vite/vite.patch": `--- a/package.json
+++ b/package.json
@@ -3,7 +3,7 @@
   "version": "7.3.8",
   "type": "module",
   "license": "MIT",
-  "author": "Evan You",
+  "author": "Patched Vite",
   "description": "Native-ESM powered web dev build tool",
   "bin": {
     "vite": "bin/vite.js"
`,
			// Registration loads rules_venv and the rules_python extension
			// even though the JavaScript targets never select this runner.
			"tools/python/BUILD.bazel": `load("@rules_venv//python:defs.bzl", "py_binary")
toolchain_type(name = "pytest_type")
toolchain(name = "pytest_toolchain", toolchain_type = ":pytest_type", toolchain = ":runner")
py_binary(name = "runner", srcs = ["runner.py"])`,
			"tools/python/runner.py": `print("unused")`,
			"tools/arduino/analysis.bzl": `load("@bazel_skylib//lib:unittest.bzl", "analysistest")
def _failure_impl(ctx):
    return analysistest.end(analysistest.begin(ctx))
failure_test = analysistest.make(_failure_impl, expect_failure = True)`,
			"tools/arduino/BUILD.bazel": `load("@rules_python//python:defs.bzl", "py_binary")
load(":analysis.bzl", "failure_test")
failure_test(name = "unused_test", target_under_test = ":builder")
toolchain_type(name = "arduino_type")
toolchain(name = "toolchain", toolchain_type = ":arduino_type", toolchain = ":builder")
py_binary(name = "builder", srcs = ["builder.py"])`,
			"tools/arduino/builder.py": `print("unused")`,
			"tf.patch":                 tfPatch,
			"3rdparty/vite/BUILD":      `exports_files(["vite.patch"])`,
			"tools/test/defs.bzl":      strings.Replace(read("tools/test/defs.bzl"), "js_test(", `js_test(exec_properties = {"Pool": "linux", "cpu": "2"},`, 1),
			"ts-version.json":          `{"devDependencies":{"typescript":"7.0.2"}}`,
			"MODULE.bazel": strings.Replace(read("MODULE.bazel"), `pnpm_lock = "//:pnpm-lock.yaml"`,
				`pnpm_lock = "//:pnpm-lock.yaml", patches = {"vite": ["//:3rdparty/vite/vite.patch"]}, patch_args = {"vite": ["-p1"]}`, 1) + ts + tfRegistration,
			"pnpm-lock.yaml": strings.Replace(read("pnpm-lock.yaml"), "      vitest:", "      vite:\n        specifier: 7.3.8\n        version: 7.3.8\n      vitest:", 1),
			"src/add.ts":     "export const add = (a: number, b: number): number => a + b;\n",
			"tsconfig.json":  `{"compilerOptions":{"target":"ES2022","module":"CommonJS","strict":true}}`,
			"BUILD": `load("@npm//:vite/package_json.bzl", vite_bin = "bin")
load("@aspect_rules_ts//ts:defs.bzl", "ts_project")
` + strings.ReplaceAll(read("BUILD"), `data = [":lib",`, `data = [":compile", ":lib",`) + `
ts_project(name = "compile", srcs = ["src/add.ts"], deps = [":lib"], tsconfig = "tsconfig.json", transpiler = "tsc")
`,
		})
		registerGazelle(t, dir, true)
		for i := range p.targets {
			file := fmt.Sprintf("case%d.test.js", i)
			writeWorkspace(t, dir, map[string]string{file: read(file) + fmt.Sprintf(`test("compiled", () => expect(require("./src/add.js").add(%d, 7)).toBe(%d));`, i, i+7)})
		}
		return dir
	}
}

func viteProducts(t testing.TB, dir, prefix string) map[string]fingerprint {
	main := vitestProject.scan(t, filepath.Join(dir, prefix+"-bin"), dir)
	const exec = "k8-opt-exec/bin"
	for name, file := range vitestProject.scan(t, filepath.Join(dir, prefix+"-out", exec), dir) {
		main["bazel-out/"+exec+"/"+name] = file
	}
	return main
}

func omitDistFiles(t *testing.T, prefix, suffix string) {
	t.Helper()
	dist := t.TempDir()
	original := os.Getenv("BAZEL_DISTDIR")
	files, err := os.ReadDir(original)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), prefix) && strings.HasSuffix(file.Name(), suffix) {
			continue
		}
		if err := os.Symlink(filepath.Join(original, file.Name()), filepath.Join(dist, file.Name())); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("BAZEL_DISTDIR", dist)
}

func (s suite) testVitest(t *testing.T, dir, local string, targets []string) {
	t.Helper()
	log := run(t, dir, s.binary, append([]string{"test", "--cache-dir=" + local, "--jobs=8"}, targets...)...)
	for i := range vitestProject.targets {
		if !bytes.Contains(log, fmt.Appendf(nil, "case%d.test.js", i)) {
			t.Fatalf("missing Vitest case %d", i)
		}
	}
}

func TestPatchedVite(t *testing.T) {
	s := setup(t)
	p := vitestProject
	checkout := patchedViteFixture(t)
	oracle := checkout()
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "test", append([]string{"--jobs=8", "--repo_env=DO_NOT_TRACK=1", "--repo_env=ASPECT_TOOLS_TELEMETRY_ENDPOINT="}, p.targets...)...)...)
	want := viteProducts(t, oracle, "bazel")
	// Exercise rules_go's offline fallback for unselected SDKs on every
	// worker, matching the oracle's --repository_disable_download.
	targets := append([]string{"--repository_disable_download"}, p.targets...)
	local := t.TempDir()
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := checkout()
		s.testVitest(t, dir, local, targets)
		if version != "" {
			got := viteProducts(t, dir, "fazel")
			compareProducts(t, want, got)
			compareProducts(t, got, want)
		}
	}
	dir := checkout()
	t.Run("reuse patched import offline", func(t *testing.T) {
		// Switching from test to build needs a new graph, but the same
		// patch and repository tools must not need another Vite tarball.
		omitDistFiles(t, "vite-7.3.8", ".tgz")
		if st := s.build(t, dir, local, targets...); st.Hit || st.Executed != 0 {
			t.Fatalf("build after test: %+v", st)
		}
	})
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	dir, local = checkout(), t.TempDir()
	t.Run("restore without SDK or npm archives", func(t *testing.T) {
		t.Setenv("BAZEL_DISTDIR", t.TempDir())
		st := s.build(t, dir, local, append([]string{"--remote-cache=" + remote.URL}, targets...)...)
		if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != 198 {
			t.Fatalf("fresh worker: %+v", st)
		}
		got := viteProducts(t, dir, "fazel")
		compareProducts(t, want, got)
		compareProducts(t, got, want)
		t.Logf("%d Bazel products matched: %+v", len(want), st)
	})
	t.Run("compile with restored SDK", func(t *testing.T) {
		omitDistFiles(t, "", ".tgz")
		writeWorkspace(t, dir, map[string]string{"src/add.ts": "export const add = (a: number, b: number): number => a - b;\n"})
		st := s.build(t, dir, local, targets...)
		got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/src/add.js"))
		if err != nil || !bytes.Contains(got, []byte("a - b")) || !st.Hit || st.Executed != 2 || st.Restored != 196 {
			t.Fatalf("TypeScript edit: %+v %s: %v", st, got, err)
		}
	})
	const patch = "3rdparty/vite/vite.patch"
	data, err := os.ReadFile(filepath.Join(dir, patch))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{patch: strings.Replace(string(data), "Patched Vite", "Edited Vite", 1)})
	st := s.build(t, dir, local, targets...)
	got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/node_modules/.aspect_rules_js/vite@7.3.8/node_modules/vite/package.json"))
	if err != nil || !bytes.Contains(got, []byte("Edited Vite")) || st.Hit || st.Executed != 1 {
		t.Fatalf("edited Vite patch: %+v: %v", st, err)
	}
	t.Logf("8 tests passed in both loader modes; %d Bazel products matched; patch edit: %+v", len(want), st)
	// A fresh worktree can select a different compiler while keeping the
	// same MODULE, BUILD and pnpm lock. Compare both configurations again.
	dir, oracle = checkout(), checkout()
	for _, w := range []string{dir, oracle} {
		writeWorkspace(t, w, map[string]string{"ts-version.json": `{"devDependencies":{"typescript":"5.8.2"}}`})
	}
	run(t, oracle, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", p.targets...)...)
	st = s.build(t, dir, local, targets...)
	old := viteProducts(t, oracle, "bazel")
	if st.Hit || st.Executed == 0 || len(old) == len(want) {
		t.Fatalf("changed TypeScript version: %+v, %d products", st, len(old))
	}
	gotProducts := viteProducts(t, dir, "fazel")
	compareProducts(t, old, gotProducts)
	compareProducts(t, gotProducts, old)
	t.Logf("TypeScript 5.8.2: %d products matched, %+v", len(old), st)
}

func TestVitestSDK(t *testing.T) {
	// The upstream ELF interpreter is absent inside the Nix build sandbox.
	checkRulesJS(t, vitestSDKProject, "build")
}

func TestNpmImport(t *testing.T) {
	checkRulesJS(t, npmProject, "build")
}

func TestPnpmTranslateLock(t *testing.T) {
	// Request a hub file as a top-level product. A worker restoring only
	// genrules can stage the consumed inputs directly from the graph.
	p := pnpmProject
	src := p.checkout(t)
	writeWorkspace(t, src, map[string]string{
		"hub/BUILD": `filegroup(name="defs", srcs=["@npm//:defs.bzl"])`,
	})
	t.Setenv(p.src, src)
	p.targets = []string{"//:all", "//hub:defs"}
	checkRulesJS(t, p, "build")
}

func TestPnpmLinkTargets(t *testing.T) {
	checkRulesJS(t, linksProject, "build")
}

func TestPnpmLinkAllPackages(t *testing.T) {
	checkRulesJS(t, linkedProject, "build")
}

func (s suite) checkProjectCaches(t *testing.T, p project, want map[string]fingerprint) (dir, local, primed string) {
	t.Helper()
	local = t.TempDir()
	for _, warm := range []bool{false, true} {
		dir = p.checkout(t)
		st := s.build(t, dir, local, p.targets...)
		if st.Hit != warm || st.Restored+st.Executed != p.actions() || st.Restored != p.expectedHits(warm) {
			t.Fatalf("warm=%t: %+v", warm, st)
		}
		compareProducts(t, want, p.productsWithCache(t, filepath.Join(dir, "fazel-bin"), local))
		t.Logf("%d artifacts match Bazel; executed=%d restored=%d", len(want), st.Executed, st.Restored)
	}
	// An empty worker must reconstruct the patched archives and generated
	// toolchain repositories from the shared graph and offline distdir.
	remote := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer remote.Close()
	primed = local
	dir, local = p.checkout(t), t.TempDir()
	dist := os.Getenv("BAZEL_DISTDIR")
	switch p.src {
	case goGenerator.src:
		// Restoring the builder and stdlib must not require the SDK archive.
		omitDistFiles(t, "go1.27.4.linux-amd64.tar.gz", "")
		defer t.Setenv("BAZEL_DISTDIR", dist)
	case lintProject.src:
		// Tool links need real executables even on a complete cache hit.
		// Restore both inspected archives without their original sources.
		omitDistFiles(t, "shellcheck-", ".tar.xz")
		omitDistFiles(t, "ruff-", ".tar.gz")
		defer t.Setenv("BAZEL_DISTDIR", dist)
	}
	st := s.build(t, dir, local, append([]string{"--jobs=8", "--remote-cache=" + remote.URL}, p.targets...)...)
	if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != p.actions() {
		t.Fatalf("fresh HTTP worker: %+v", st)
	}
	compareProducts(t, want, p.productsWithCache(t, filepath.Join(dir, "fazel-bin"), local))
	t.Logf("fresh HTTP worker restored %d actions with zero BUILD evaluations", st.Restored)
	return dir, local, primed
}

func checkRulesJS(t *testing.T, p project, command string) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	oracle := p.checkout(t)
	args := bazel9Args(t.TempDir(), command, "--test_output=errors", "--nocache_test_results", "--jobs=8")
	run(t, oracle, os.Getenv("BAZEL_9"), append(args, p.targets...)...)
	want := p.products(t, filepath.Join(oracle, "bazel-bin"))
	dir, local, primed := s.checkProjectCaches(t, p, want)
	if p.translatesLock() {
		if p.src == linkedProject.src {
			if got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/result.txt")); err != nil || string(got) != "9\n" {
				t.Fatalf("linked JSONPath query: %q, %v", got, err)
			}
			// Damage a member of an already published large tree, keeping
			// size, mtime and executable bits. A warm hit must repair it.
			member := filepath.Join(dir, "fazel-bin/node_modules/typescript/lib/typescript.js")
			info, err := os.Stat(member)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(member, 0755); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(member, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteAt([]byte("broken"), 0)
			if closeErr := f.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			if err := os.Chmod(member, info.Mode()); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(member, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 0 {
				t.Fatalf("dirty SDK restore: %+v", st)
			}
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
			// Exercise separate execution trees and replacement of a dirty
			// directory in an existing checkout, including stale members.
			writeWorkspace(t, dir, map[string]string{"fazel-bin/node_modules/chalk/stale": "obsolete"})
			s.build(t, dir, local, append([]string{"--spawn_strategy=isolated"}, p.targets...)...)
			compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
			dir = p.checkout(t)
		} else if p.src == pnpmProject.src {
			checkPnpmHub(t, oracle, local)
		}
		edited, rerun := p.editedLock()
		editPnpm(t, dir)
		run(t, dir, os.Getenv("BAZEL_9"), append(args, p.targets...)...)
		if st := s.build(t, dir, local, p.targets...); st.Hit || st.Executed != rerun || st.Restored != p.actions()-rerun {
			t.Fatalf("changed TypeScript resolution: %+v", st)
		}
		compareProducts(t, edited.products(t, filepath.Join(dir, "bazel-bin")), edited.products(t, filepath.Join(dir, "fazel-bin")))
		// The edited workspace must not evict the graph restored over HTTP.
		back := p.checkout(t)
		if st := s.build(t, back, local, p.targets...); !st.Hit || st.Evaluations != 0 || st.Restored != p.actions() {
			t.Fatalf("original pnpm lockfile in a fresh workspace: %+v", st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(back, "fazel-bin")))
		// An absent sibling .npmrc is also an input to the extension.
		writeWorkspace(t, dir, map[string]string{".npmrc": "ignore-scripts=true\n"})
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//:all")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("Undeclared .npmrc")) {
			t.Fatalf("expected rules_js to reject undeclared .npmrc: %v %s", err, log)
		}
		return
	}
	if p.src == npmProject.src {
		other := p.checkout(t)
		editNpm(t, other)
		run(t, other, os.Getenv("BAZEL_9"), append(args, p.targets...)...)
		t.Run("reuse unchanged imports offline", func(t *testing.T) {
			// The new release is available, but the original Vitest tarball
			// is now only in the verified repository cache.
			omitDistFiles(t, "vitest-", ".tgz")
			local := t.TempDir()
			offline := append([]string{"--repository_disable_download"}, p.targets...)
			cmd := exec.CommandContext(t.Context(), s.binary, append([]string{"build", "--cache-dir=" + local}, offline...)...)
			cmd.Dir = p.checkout(t)
			if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("vitest-3.2.6.tgz")) || !bytes.Contains(log, []byte("downloads disabled")) {
				t.Fatalf("expected missing offline Vitest: %v %s", err, log)
			}
			if os.Getenv("FAZEL_TEST_NETWORK") == "1" {
				// A cold cache needs the missing tarball. Drop the expanded
				// repositories to force an offline reconstruction from the pin.
				for _, warm := range []bool{false, true} {
					args := p.targets
					if warm {
						if err := os.RemoveAll(filepath.Join(local, "repositories")); err != nil {
							t.Fatal(err)
						}
						args = offline
					}
					fresh := p.checkout(t)
					st := s.build(t, fresh, local, args...)
					if st.Hit != warm || st.Restored != p.expectedHits(warm) {
						t.Fatalf("npm fetch warm=%v: %+v", warm, st)
					}
					compareProducts(t, want, p.products(t, filepath.Join(fresh, "fazel-bin")))
				}
			}
			if st := s.build(t, other, primed, offline...); st.Hit || st.Executed != 2 || st.Restored != p.actions()-2 {
				t.Fatalf("changed @vitest/pretty-format: %+v", st)
			}
			compareProducts(t, p.products(t, filepath.Join(other, "bazel-bin")), p.products(t, filepath.Join(other, "fazel-bin")))
		})
		// A stale or incorrect lockfile pin must fail even with the original
		// tarball already present in the local repository cache.
		module := filepath.Join(dir, "MODULE.bazel")
		data, err := os.ReadFile(module)
		if err != nil {
			t.Fatal(err)
		}
		i := bytes.Index(data, []byte("sha512-"))
		if i < 0 {
			t.Fatal("missing npm integrity pin")
		}
		i += len("sha512-")
		if data[i] == 'A' {
			data[i] = 'B'
		} else {
			data[i] = 'A'
		}
		if err := os.WriteFile(module, data, 0644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+primed, "//:all")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("download checksum mismatch")) {
			t.Fatalf("expected npm integrity failure: %v %s", err, log)
		}
		return
	}
	// Two worktrees can select different copy tools for the same labels.
	// Switching back must reuse the first worktree's analysis and actions.
	other := p.checkout(t)
	editCoreutils(t, other)
	if st := s.build(t, other, local, p.targets...); st.Hit || st.Executed != 10 || st.Restored != p.actions()-10 {
		t.Fatalf("changed coreutils: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(other, "fazel-bin")))
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Restored != p.actions() {
		t.Fatalf("original coreutils: %+v", st)
	}
	if command == "build" {
		return
	}
	log := run(t, dir, s.binary, append([]string{"test", "--jobs=8", "--cache-dir", local}, p.targets...)...)
	for i := range p.targets {
		if !bytes.Contains(log, fmt.Appendf(nil, "case%d.test.js", i)) {
			t.Fatalf("missing case %d in Vitest output: %s", i, log)
		}
	}
	t.Log("8 Vitest targets passed with Bazel 9.3.3 and Fazel")
	// A failure must neither suppress a sibling's results nor get lost
	// when the other worker succeeds.
	writeWorkspace(t, dir, map[string]string{
		"case0.test.js": `test("regression", () => { throw Error("broken total") })`,
	})
	cmd := exec.CommandContext(t.Context(), s.binary, "test", "--jobs=2", "--cache-dir", local, p.targets[0], p.targets[1])
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), "broken total") || !strings.Contains(stdout.String(), "case1.test.js") {
		t.Fatalf("expected one failure and one pass: %v\n%s%s", err, &stdout, &stderr)
	}
	// rules_nodejs reads the root's label-valued tag. A changed .nvmrc must
	// invalidate analysis even though override_repo still supplies the SDK.
	dir = p.checkout(t)
	module, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": string(module) + "\n" + `node.toolchain(node_version_from_nvmrc = "//:.nvmrc")`,
		".nvmrc":       "24.22.1",
	})
	s.build(t, dir, local, p.targets...)
	writeWorkspace(t, dir, map[string]string{".nvmrc": "broken"})
	cmd = exec.CommandContext(t.Context(), s.binary, append([]string{"build", "--cache-dir", local}, p.targets...)...)
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("Invalid node version: broken")) {
		t.Fatalf("expected rules_nodejs to reject edited .nvmrc: %v\n%s", err, log)
	}
}

// Compare the full generated repository, including workspace importers
// outside the root package. Bazel adds its own empty repository marker.
func checkPnpmHub(t *testing.T, oracle, local string) {
	t.Helper()
	hub := filepath.Join(oracle, "bazel-"+filepath.Base(oracle), "external", "aspect_rules_js++npm+npm")
	want := pnpmProject.scan(t, hub, oracle)
	delete(want, "REPO.bazel")
	if len(want) != 114 {
		t.Fatalf("expected 114 files from npm_translate_lock, got %d", len(want))
	}
	candidates, err := filepath.Glob(filepath.Join(local, "repositories", "*", "defs.bzl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range candidates {
		data, err := os.ReadFile(file)
		if err == nil && sha256.Sum256(data) == want["defs.bzl"].hash {
			compareProducts(t, want, pnpmProject.scan(t, filepath.Dir(file), local))
			t.Logf("all %d generated npm hub files match Bazel on the HTTP worker", len(want))
			return
		}
	}
	t.Fatal("missing generated npm hub")
}

// Compile and link across repository boundaries. Both worktrees contain
// independent copies of the full RE2 checkout at a workspace-relative path.
func TestExternalCC(t *testing.T) {
	s := setup(t)
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": `workspace(name="consumer")
local_repository(name="regex", path="vendor/re2")`,
			"BUILD": `cc_binary(name="match", srcs=["main.cc"], deps=["@regex//:re2"])`,
			"main.cc": `#include "re2/re2.h"
int main() { return !RE2::FullMatch("fazel", "[a-z]+"); }`,
		})
		if err := os.CopyFS(filepath.Join(dir, "vendor/re2"), os.DirFS(os.Getenv("RE2_SRC"))); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	p := project{name: "external RE2", count: 24}
	want := p.products(t, s.bazel(t, checkout(), "--dynamic_mode=off", "//:match"))
	cache := t.TempDir()
	for _, warm := range []bool{false, true} {
		dir := checkout()
		st := s.build(t, dir, cache, "//:match")
		if st.Hit != warm || warm && (st.Executed != 0 || st.Restored != p.actions()) {
			t.Fatalf("warm=%v: %+v", warm, st)
		}
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
		run(t, dir, filepath.Join(dir, "fazel-bin", "match"))
		t.Logf("external RE2 consumer matches Bazel; executed=%d restored=%d", st.Executed, st.Restored)
	}
}

func BenchmarkUpstream(b *testing.B) {
	benchmarkProjects(b, upstreamProjects, upstreamScope)
}

func BenchmarkVitest(b *testing.B) {
	benchmarkProjects(b, []project{vitestProject, vitestSDKProject}, `- Both tools build eight js_test targets with the upstream rules_js 3.6.1
  rules and lockfile-pinned Vitest. The rules_nodejs and bazel_lib extensions
  register toolchains. The first fixture uses the Nix Node.js runtime.
  The Node SDK variant uses the official Node.js 22.23.4 Linux archive,
  including npm and headers, without any toolchain repository overrides.
  bazel_lib extracts the official uutils coreutils 0.5.0 Linux x86-64 archive.
  The fixture patches launcher shebangs for the Nix sandbox. Bazel 9.3.3
  runs in batch mode with local execution and a fresh output base. Bazel
  itself is pre-extracted. All dependencies are available offline.
- npm_translate_lock and npm_link_all_packages generate the Vitest graph.
  The 819 products include 52 package trees containing 722 files, 79 relative
  links, eight launchers, eight test files, an entry point and a js_library
  source. Runfiles trees and manifests are excluded. Bazel downloads all
  intermediate outputs on disk hits so the same products can be compared.
  Fazel restores 149 actions warm and 148 after one test file changes.
  Switching coreutils to 0.1.0 invalidates analysis and ten copies. Returning
  to 0.5.0 must reuse the original analysis and all 149 actions.
- Each round starts with empty action and repository caches. The warm and
  edit builds reuse these caches. Tool order alternates across rounds.
  Timings exclude workspace setup, output comparison and test execution.
`)
}

func BenchmarkNpm(b *testing.B) {
	benchmarkProjects(b, []project{npmProject, pnpmProject, linksProject, linkedProject}, `- The [Nix fixture](../integration/npm.nix) maps the Linux x86-64 glibc
  entries from Vitest's npm lockfile to 51 distinct upstream npm_import tags.
  rules_js 3.6.1 runs its repository rules with pinned bsdtar and coreutils.
  Both tools use the same offline registry and distdir.
- The 103 products are 51 tarballs, 51 package.json files and the Vitest
  package_json.bzl generated by rules_js. The edit rolls @vitest/pretty-format
  from 3.2.7 back to the nested 3.2.6 pin. Only its two copies rerun.
- The second workload translates the original rules_js 3.6.1 workspace
  lockfile with npm_translate_lock and upstream yq 4.45.2. It builds the
  generated defs.bzl and seven root resolved.json files. Changing the root
  TypeScript resolution from 5.8.2 to 5.6.3 reruns two copies.
- The third workload also loads the generated definitions and their 907
  link modules. It calls npm_link_targets for production and development
  dependencies in all 14 importers and emits the ordered labels as JSON.
- The fourth runs npm_link_all_packages, extracts eight package trees,
  creates ten relative links and uses the linked TypeScript compiler and
  Node types to build an app that runs JSONPath Plus and Chalk. The version
  edit replaces TypeScript and its link and recompiles the app. The emitted
  JavaScript is unchanged, so Fazel reuses the runtime result.
- Returning to the original dependency versions in a fresh workspace
  must restore both the original analysis graph and all its actions.
- Bazel 9.3.3 runs in batch mode with local execution and a fresh output base.
  Each round starts with empty repository and action caches. Tool order
  alternates. Timings exclude workspace setup and artifact comparison.
`)
}

func editNpm(t testing.TB, dir string) {
	if err := os.Rename(filepath.Join(dir, "MODULE.rollback"), filepath.Join(dir, "MODULE.bazel")); err != nil {
		t.Fatal(err)
	}
}

func editPnpm(t testing.TB, dir string) {
	t.Helper()
	name := filepath.Join(dir, "pnpm-lock.yaml")
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// Both versions already have complete resolutions in the lockfile.
	updated := bytes.Replace(data, []byte("version: 5.8.2\n"), []byte("version: 5.6.3\n"), 1)
	if err := os.WriteFile(name, updated, 0644); err != nil {
		t.Fatal(err)
	}
}

func editVitest(t testing.TB, dir string) {
	writeWorkspace(t, dir, map[string]string{
		"case0.test.js": `const total = require("./src/total.js");
test("negative values", () => expect(total([-1, 7])).toBe(6));`,
	})
}

func editCoreutils(t testing.TB, dir string) {
	data, err := os.ReadFile(filepath.Join(dir, "MODULE.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": strings.Replace(string(data), `tools.coreutils(version = "0.5.0")`, `tools.coreutils(version = "0.1.0")`, 1),
	})
}

func BenchmarkRegistry(b *testing.B) {
	benchmarkProjects(b, []project{registryProject, loggingProject}, registryScope+loggingScope)
}

func BenchmarkLogging(b *testing.B) {
	benchmarkProjects(b, []project{loggingProject}, loggingScope)
}

func BenchmarkJava(b *testing.B) {
	benchmarkProjects(b, []project{javaProject}, `- Build the root package of bazelbuild/examples/java-tutorial at b3cd192.
  Its original BUILD loads java_binary from rules_java 7.11.1. The separate
  cmdline exercise references a greeter target absent from the upstream BUILD.
- Both tools target Java 17 with the Nix OpenJDK 21 local runtime and
  JavaBuilder 13.8. Both compile and run rules_java's DumpPlatformClassPath.
- Compare the launcher, application JAR, native header JAR, dependency and
  manifest protos, two toolchain classes and the 139,500,648-byte platform
  JAR. Exclude JavaBuilder scratch directories, runfiles and parameter files.
  Fazel runs four actions cold and must restore all four warm.
`)
}

func BenchmarkTransitions(b *testing.B) {
	benchmarkProjects(b, []project{transitionsProject}, `- Build ten targets from six packages in the original bazelbuild/examples
  configurations workspace. Skylib 1.7.1 supplies the build setting rules.
  The CPU and provider examples run during analysis and produce no files.
- Compare two wrapper binaries plus nine products in three transitioned
  output trees, including their configuration fingerprints. A shared C++
  library compiles twice with different feature defines. The test wrapper
  transitions test_arg. Both tools use the pinned shell PATH for run_shell.
  Running the binaries and test is outside the build timings.
`)
}

func BenchmarkSQLite(b *testing.B) {
	benchmarkProjects(b, []project{sqliteProject}, `- A one-line consumer MODULE.bazel requests sqlite3 3.49.1. Both tools
  build all three targets listed in the Bazel Central Registry presubmit
  using the original SQLite amalgamation ZIP and registry BUILD.bazel and
  MODULE.bazel overlays. Nix pins the registry, archive and toolchains.
- Compare both PIC objects, the static and shared libraries and the SQLite
  shell. All five Fazel actions must restore on a fresh warm build.
`)
}

func BenchmarkExtensions(b *testing.B) {
	benchmarkProjects(b, extensionProjects, `- Both upstream MODULE.bazel files reference the original sibling librarian
  module. Its Starlark extension runs librarian.py to select editions across
  modules and its repository rule runs the same Python tool to fetch each book.
- The development dependency case excludes a transitive dev-only tag. Each
  project's genrule assembles the two books into a single artifact. Warm Fazel
  builds reuse the generated repositories and restore the genrule output.
`)
}

func BenchmarkRuntime(b *testing.B) {
	benchmarkProjects(b, []project{runtimeProject, variablesProject, filtersProject, wrappersProject}, `- The original bazelbuild/examples rules workspace at b3cd192 generates a
  fortune script and its data, a line-length test, two shell executables and
  a library script, plus a C++ source, object and binary via rules_cc 0.0.9.
- Bazel uses the Nix shell wrapper for the fortune rule's run_shell command.
  All nine files are compared. Fazel restores all nine actions warm.
  Program invocation and test execution are outside the build timings.
- The complete make-variables workspace builds testapp:all. Its five genrules
  produce six files with predefined variables, paths and a custom variable
  from a Starlark TemplateVariableInfo provider. The comparison also checks
  the app binary and its object in both target and exec configurations.
- The shell generators compute three hashes and concatenate HTML. Both tools
  use the original BUILD and .bzl files. Nix replaces only three interpreter
  lines so the scripts can find grep, tr and cat in an empty action environment.
  The comparison includes two intermediate files and the three executable
  symlinks, checking their checkout-relative targets, modes and script bytes.
- Skylib wraps C++ binaries and shell scripts with native_binary, native_test
  and copy_file. The 27 products include links to sources and generated files.
  Six hard copies explicitly disable caching and run again on warm builds.
`)
}

func BenchmarkGenerator(b *testing.B) {
	benchmarkProjects(b, []project{generatorProject}, generatorScope)
}

func BenchmarkExec(b *testing.B) {
	benchmarkProjects(b, []project{generatorProject, flatbuffersProject}, generatorScope+flatbuffersScope)
}

func benchmarkProjects(b *testing.B, projects []project, scope string) {
	s := setup(b)
	if projects[0].name == otelProject.name {
		// Build Fazel with its own module cache before switching to Gazelle's proxy.
		gazelleCaches(b, "OTEL_MODULE_PROXY")
	}
	bazel, version := "bazel", "7.6.0"
	descriptors := projects[0].src == descriptorProject.src
	pyProto := projects[0].src == pyProtoProject.src
	pyExec := projects[0].name == pyExecProject.name
	pyTool := projects[0].name == pyToolProject.name
	goTool := projects[0].src == goGenerator.src
	images := projects[0].src == imageProject.src || projects[0].src == jammyProject.src
	imageIndex := projects[0].name == imageIndexProject.name
	pyImage := projects[0].name == pyImageProject.name
	jsLayer := projects[0].name == jsLayerProject.name
	metadata := projects[0].metadataBenchmark()
	modernCC := projects[0].src == modernConversionProject.src
	modern := descriptors || pyProto || goTool || images || modernCC || metadata || projects[0].src == vitestProject.src || projects[0].src == npmProject.src || projects[0].name == tarProject.name || projects[0].usesVenv() || projects[0].src == lintProject.src
	if modern {
		bazel, version = os.Getenv("BAZEL_9"), "9.3.3"
	}
	b.Setenv("USE_BAZEL_VERSION", version)
	b.Setenv("MY_SHELL_BIN_PATH", os.Getenv("BAZEL_SH"))
	install := b.TempDir()
	profile := filepath.Join(b.TempDir(), "profile.gz")
	// Exclude one-time unpacking of Bazel itself from both cold and warm.
	run(b, s.repo, bazel, "--batch", "--nohome_rc", "--output_user_root="+install, "version")
	type sample struct{ faz, baz, analysis, inputs, execution, init, build []time.Duration }
	type buildTier struct {
		name      string
		edit      func(testing.TB, string)
		rerun     int
		changed   bool
		reanalyze bool
		sameDir   bool
		http      bool
		summary   string
	}
	tiers := []buildTier{{name: "Cold", reanalyze: true}, {name: "Warm disk"}}
	var editSource func(testing.TB, string)
	var checkArchive func(testing.TB, string)
	var changedProduct string
	cacheableActions, rerun := projects[0].actions(), 3
	strategy := "local"
	if len(projects) == 1 {
		switch projects[0].src {
		case starlarkProject.src:
			if projects[0].name == javaResources.name {
				editSource, changedProduct, rerun = editJavaResource, processorJar, 1
				cacheableActions = 81 // Bazel builds platformclasspath in both configurations.
			}
		case "MODULE_LICENSE_SRC":
			editSource, changedProduct, rerun = editLicense, "manifest.json", 2
			cacheableActions = 1 // Bazel writes the JSON internally.
		case "MODULE_ANDROID_SRC":
			editSource, changedProduct, rerun = editAndroid, "app/manifests.sha256", 2
			cacheableActions = 1 // Bazel writes the XML internally.
		case vitestProject.src:
			if jsLayer {
				editSource, changedProduct, rerun = editJSLayer, "app/layers_app.tar", 2
				cacheableActions = 60 // 52 package trees, two copies, splitter and five tar actions
			}
		case jammyProject.src:
			editSource, changedProduct, rerun = editJammy, "image_oci_layout.tar", 2
			cacheableActions = 5 // Bazel writes the empty labels file internally.
		case imageProject.src:
			editSource, changedProduct = editImage, "maestro/otel_collector/image_oci_layout.tar"
			cacheableActions = 8 // the shared labels file is an internal write
			if imageIndex {
				editSource, changedProduct, rerun = editImageIndex, "multi/image_oci_layout.tar", 6
				cacheableActions = 9 // labels and repository mappings are internal
			} else if pyImage {
				editSource, changedProduct = editPyImage, "tools/oci/hermetic_python/image_oci_layout.tar"
				cacheableActions, rerun = 4, 4 // Bazel creates the launcher and venv internally.
			}
		case goGenerator.src:
			editSource, changedProduct, rerun = editGoAPI, "schema.json", 4
			cacheableActions, strategy = 6, "processwrapper-sandbox"
			if projects[0].name == goImageProject.name {
				editSource, changedProduct, rerun = editGoImage, "maestro/otel_collector/image_oci_layout.tar", 7
				cacheableActions = 14
			} else if projects[0].name == otelProject.name {
				editSource, changedProduct, rerun = editOtel, "lib/observability/observability.x", 1
				cacheableActions = 179 // builder, stdlib and 177 Go packages
			}
		case conversionProject.src, modernConversionProject.src:
			editSource, checkArchive, changedProduct = editConversion, checkConversion, "cctest"
		case descriptorProject.src:
			editSource, changedProduct, rerun = editProto, "ortools.pb", 4
		case pyProtoProject.src:
			editSource, changedProduct, rerun = editProto, "ortools/math_opt/solvers/glpk_pb2.pyi", 4
			cacheableActions = pyProtoProject.actions() - 1 // Bazel creates virtual imports and launchers internally.
			if pyTool {
				editSource, changedProduct, rerun = editPyTool, "report.bin", 1
				cacheableActions = 52 // 51 protoc spawns and the Python tool
			}
		case ccAPIProject.src:
			editSource, changedProduct = editCCAPI, "examples/my_c_archive/main"
			checkArchive = func(t testing.TB, bin string) { run(t, bin, filepath.Join(bin, changedProduct)) }
		case venvProject.src:
			editSource, changedProduct = editVenv, "python/mypy/index/sources.sha256"
			cacheableActions, rerun = 2, 1 // Bazel's FileWrite is internal.
		case ruffProject.src:
			editSource, cacheableActions, rerun = editRuff, 1, 1
		case lintProject.src:
			editSource, changedProduct, cacheableActions = editLint, "python.AspectRulesLintRuff.out.exit_code", 6
		}
	}
	var bazelRemote, fazelRemote *httptest.Server
	var seed map[string]fingerprint
	modernArgs := func(p project, flags ...string) []string {
		if modernCC {
			flags = append(flags, "--dynamic_mode=off", "--features=-supports_start_end_lib")
		} else if descriptors || pyProto || goTool || images {
			flags = append(flags, "--shell_executable="+os.Getenv("EXAMPLES_SHELL"))
		}
		if goTool {
			flags = append(flags, "--spawn_strategy="+strategy)
			if p.name == otelProject.name {
				flags = append(flags, gazelleRepoFlags...)
			}
		}
		return append(bazel9Args(install, "build", flags...), p.targets...)
	}
	remoteArgs := func(p project) []string {
		flags := []string{"--remote_cache=" + bazelRemote.URL, "--repository_cache=" + b.TempDir(), "--profile=" + profile}
		if modern {
			flags = append(flags, "--remote_download_outputs=all", "--repo_contents_cache="+b.TempDir(), "--jobs=8")
			return modernArgs(p, flags...)
		}
		return append(bazelArgs(install, true, flags...), p.bazelTargets()...)
	}
	if editSource != nil {
		p := projects[0]
		same := "1 process: 1 internal"
		if modern {
			count := p.actions()
			if modernCC || descriptors || p.name == goGenerator.name || pyTool {
				count += 4 // Bazel also counts internal actions for the executable.
			} else if pyExec || p.src == lintProject.src {
				count += 8 // Two launchers, each with four internal runfiles actions.
			}
			same = fmt.Sprintf("%d action cache hit", count)
		}
		edit := buildTier{name: "Source edit", sameDir: true, edit: editSource, rerun: rerun, changed: true, summary: fmt.Sprintf("%d %s", rerun, strategy)}
		if metadata {
			edit.name, edit.reanalyze, edit.summary = "Metadata edit", true, "1 local"
		}
		tiers = []buildTier{
			{name: "Cold", reanalyze: true, summary: fmt.Sprintf("%d %s", cacheableActions, strategy)},
			{name: "Same checkout", sameDir: true, summary: same},
			{name: "Fresh checkout, disk", summary: fmt.Sprintf("%d disk cache hit", cacheableActions)},
			{name: "Fresh worker, HTTP", http: true, summary: fmt.Sprintf("%d remote cache hit", cacheableActions)},
			edit,
		}
		if p.name == otelProject.name {
			tiers = slices.Insert(tiers, 2, buildTier{name: "Same checkout, repeat", sameDir: true, summary: same})
		}
		bazelRemote = httptest.NewServer(bazelHTTP(cache.Store{Dir: b.TempDir()}))
		defer bazelRemote.Close()
		bz, fz, local := p.checkout(b), p.checkout(b), b.TempDir()
		run(b, bz, bazel, remoteArgs(p)...)
		seed = p.products(b, filepath.Join(bz, "bazel-bin"))
		s.build(b, fz, local, p.buildArgs()...)
		compareProducts(b, seed, p.productsWithCache(b, filepath.Join(fz, "fazel-bin"), local))
		if checkArchive != nil {
			checkArchive(b, filepath.Join(bz, "bazel-bin"))
			checkArchive(b, filepath.Join(fz, "fazel-bin"))
		}
		fazelRemote = httptest.NewServer(cache.Store{Dir: local}.Handler())
		defer fazelRemote.Close()
	}
	if len(projects) == 1 || modern {
		switch projects[0].src {
		case tarProject.src:
			tiers = append(tiers, buildTier{name: "Release notes edit", edit: editTar, rerun: 1, changed: true})
		case npmProject.src:
			tiers = append(tiers, buildTier{name: "Package version edit", edit: editNpm, rerun: 2, changed: true, reanalyze: true},
				buildTier{name: "Original versions", changed: true})
		case vitestProject.src:
			if !jsLayer {
				tiers = append(tiers, buildTier{name: "Test source edit", edit: editVitest, rerun: 1, changed: true},
					buildTier{name: "Coreutils version edit", edit: editCoreutils, rerun: 10, changed: true, reanalyze: true},
					buildTier{name: "Original toolchain"})
			}
		case starlarkProject.src:
			if projects[0].name == starlarkProject.name {
				tiers = append(tiers, buildTier{name: "JUnit implementation edit", edit: editJUnit, rerun: 1},
					buildTier{name: "Processor edit", edit: editJavaProcessor, rerun: 5, changed: true})
			}
		case protoProject.src:
			tiers = append(tiers, buildTier{name: "GLPK schema edit", edit: editProto, rerun: 13, changed: true})
		case glopProject.src:
			tiers = append(tiers, buildTier{name: "Objective edit", edit: editGlop, rerun: 2, changed: true})
		case cpsatProject.src:
			tiers = append(tiers, buildTier{name: "Runner edit", edit: editCPSAT, rerun: 2, changed: true})
		}
	}
	results := make([][]sample, len(projects))
	for i := range results {
		results[i] = make([]sample, len(tiers))
	}
	for b.Loop() {
		for i, p := range projects {
			bazelCache, fazelCache := b.TempDir(), b.TempDir()
			want := seed
			coldDirs := map[string]string{}
			for tier, state := range tiers {
				p := p
				if state.edit != nil && p.translatesLock() {
					p, state.rerun = p.editedLock()
					state.edit = editPnpm
				}
				hits := p.expectedHits(tier != 0) - state.rerun
				if state.changed {
					want = nil
				}
				row := &results[i][tier]
				tools := []string{"bazel", "fazel"}
				if len(row.baz)%2 == 1 {
					slices.Reverse(tools)
				}
				for _, tool := range tools {
					dir := coldDirs[tool]
					if !state.sameDir {
						dir = p.checkout(b)
					}
					if tier == 0 {
						coldDirs[tool] = dir
					}
					if state.edit != nil {
						state.edit(b, dir)
					}
					program := s.binary
					local := fazelCache
					if state.http {
						local = b.TempDir()
					}
					args := []string{"build", "--stats", "--cache-dir=" + local}
					if state.http {
						args = append(args, "--remote-cache="+fazelRemote.URL)
					}
					args = append(args, p.buildArgs()...)
					if tool == "bazel" {
						program = bazel
						if state.http {
							args = remoteArgs(p)
						} else if modern {
							args = modernArgs(p, "--remote_download_outputs=all", "--disk_cache="+bazelCache+"/actions",
								"--repository_cache="+bazelCache+"/repos", "--profile="+profile)
							if editSource != nil {
								args = append(args, "--jobs=8", "--repo_contents_cache="+bazelCache+"/contents")
							}
						} else {
							args = append(bazelArgs(install, true, "--disk_cache="+bazelCache, "--profile="+profile), p.bazelTargets()...)
						}
					}
					cmd := exec.CommandContext(b.Context(), program, args...)
					cmd.Dir = dir
					var stderr bytes.Buffer
					cmd.Stderr = &stderr
					start := time.Now()
					log, err := cmd.Output()
					elapsed := time.Since(start)
					if err != nil {
						b.Fatalf("%s: %v\n%s%s", cmd, err, log, &stderr)
					}
					if tool == "bazel" {
						log = append(log, stderr.Bytes()...)
						disk := bytes.Contains(log, []byte("disk cache hit"))
						local := bytes.Contains(log, []byte(" "+strategy+"."))
						// Bazel runs FileWrite internally, outside its disk action cache.
						cacheable := p.src != "MODULE_SHELL_SRC"
						expectDisk := cacheable && tier != 0 && !state.http && !state.sameDir
						if state.summary != "" && !bytes.Contains(log, []byte(state.summary)) {
							b.Fatalf("expected %s: %s", state.summary, log)
						}
						if disk != expectDisk || local != (cacheable && hits < p.actions()) {
							b.Fatalf("unexpected Bazel action summary: %s", log)
						}
						row.baz = append(row.baz, elapsed)
						init, build := bazelPhases(b, profile)
						row.init = append(row.init, init)
						row.build = append(row.build, build)
					} else {
						var st stats
						if json.Unmarshal(log, &st) != nil || st.Hit == state.reanalyze || st.Restored != hits || state.http && st.Evaluations != 0 {
							b.Fatalf("unexpected Fazel action summary: %s", log)
						}
						if st.Restored+st.Executed != p.actions() {
							b.Fatalf("incomplete %s build: %s", p.name, log)
						}
						row.faz = append(row.faz, elapsed)
						row.analysis = append(row.analysis, time.Duration(st.Analysis)*time.Microsecond)
						row.inputs = append(row.inputs, time.Duration(st.Inputs)*time.Microsecond)
						row.execution = append(row.execution, time.Duration(st.Execution)*time.Microsecond)
					}
					// Bazel consumes the splitter's unused-inputs list in memory on
					// disk and HTTP hits. Its five downstream lists are ordinary files.
					if jsLayer && tool == "bazel" && tier != 0 && !state.sameDir {
						cached := p
						cached.count--
						got := cached.products(b, filepath.Join(dir, "bazel-bin"))
						const list = "app/layers_splitter_unused_inputs.txt"
						if _, present := got[list]; present {
							b.Fatalf("expected only %s to be absent", list)
						}
						compareProducts(b, got, seed)
						b.Logf("%s tier=%d %s %s: %d artifacts", p.name, tier, tool, elapsed, len(got))
						continue
					}
					got := p.productsWithCache(b, filepath.Join(dir, tool+"-bin"), local)
					if state.changed && changedProduct != "" && got[changedProduct] == seed[changedProduct] {
						b.Fatalf("source edit did not change %s", changedProduct)
					}
					if checkArchive != nil {
						checkArchive(b, filepath.Join(dir, tool+"-bin"))
						if state.changed && p.src == ccAPIProject.src {
							for name, file := range seed {
								changes := name == changedProduct || name == "examples/my_c_archive/object.o" || name == "examples/my_c_archive/archive.a"
								if (file != got[name]) != changes {
									b.Fatalf("%s: unexpected invalidation of %s after editing foo.c", tool, name)
								}
							}
						}
					}
					if p.src == glopProject.src {
						checkGlop(b, dir, filepath.Join(dir, tool+"-bin"), state.edit != nil)
					}
					if p.src == cpsatProject.src {
						checkCPSAT(b, filepath.Join(dir, tool+"-bin"), state.edit != nil)
					}
					if want == nil {
						want = got
					} else {
						compareProducts(b, want, got)
					}
					b.Logf("%s tier=%d %s %s: %d artifacts", p.name, tier, tool, elapsed, len(got))
				}
			}
		}
	}
	var report strings.Builder
	title, inputs := "Upstream Bazel target benchmarks", "Both tools use the upstream BUILD files and macros."
	if modern {
		title, inputs = "Linked Vitest builds with Bazel 9", "Both tools use the [same fixture](../integration/js.nix)."
		if projects[0].src == npmProject.src {
			title, inputs = "npm imports, pnpm linking and TypeScript with Bazel 9", "Both tools use the [same fixtures](../integration/npm.nix)."
		} else if projects[0].name == tarProject.name {
			title, inputs = "Brotli source packaging with Bazel 9", "Both tools use the upstream tar.bzl macro and toolchains."
		} else if projects[0].src == venvProject.src {
			title, inputs = "Python source indexing with rules_venv", "Both tools run the upstream library rule and lint aspect."
		} else if projects[0].src == ruffProject.src {
			title, inputs = "Ruff linting with rules_venv", "Both tools run the upstream Python library rule and Ruff aspect."
		}
	}
	if len(projects) == 1 && projects[0].src == "MODULE_FANOUT_SRC" {
		title = "Generated header scaling benchmark"
		inputs = "Both tools build the same synthetic library with the upstream enum generator."
	}
	if projects[0].name == providersProject.name {
		title = "Starlark providers and transitive files"
		inputs = "Both tools run the original provider examples and a synthetic graph using the same upstream library rule."
	}
	workspace := "uses a fresh workspace"
	if checkArchive != nil {
		title = "C++ archive linking with double-conversion 3.3.0"
		if modernCC {
			title, inputs = "Starlark C++ tests with double-conversion and Bazel 9", "Both tools use the upstream BUILD and rules_cc 0.2.30."
		}
		if projects[0].src == ccAPIProject.src {
			title = "Starlark compilation and archive linking with rules_cc 0.0.14"
		}
		workspace = "builds the upstream " + projects[0].targets[0] + " target"
	} else if projects[0].name == javaResources.name {
		title = "Java test resources with rules_java and Bazel 7"
		workspace = "builds Bazel's Starlark annotation processor test"
	} else if projects[0].src == "MODULE_ANDROID_SRC" {
		title = "Android manifest generation with Bazel 9"
		inputs = "Both tools run the [same fixture](../integration/android_test.go) with unmodified rules_android 0.7.1."
		workspace = "builds Android manifests and their checksum index"
	} else if projects[0].src == "MODULE_LICENSE_SRC" {
		title = "License reports with rules_license and Bazel 9"
		inputs = "Both tools use the [same graph](../integration/providers_test.go) and unmodified rules_license 1.0.0."
		workspace = "builds a license inventory and its checksum"
	} else if jsLayer {
		title = "JavaScript image layers with rules_js and Bazel 9"
		inputs = "Both tools use the [same fixture](../integration/node_test.go), rules_js 3.6.1 and tar.bzl 0.10.4."
		workspace = "builds five image layers for a Vitest runner"
	} else if images {
		title = "OCI image builds with rules_img and Bazel 9"
		inputs = "Both tools use the [same fixture](../integration/image_test.go), upstream rules_img 0.3.28 and its pinned Linux tool."
		workspace = "builds two image manifests and their OCI tarballs"
		if projects[0].src == jammyProject.src {
			title = "Ubuntu Jammy certificate layers with Bazel 9"
			workspace = "extracts a Debian package and builds an OCI image and tarball"
		} else if imageIndex {
			title = "Multi-platform OCI index with rules_img and Bazel 9"
			workspace = "builds an AMD64 and ARM64 image index, OCI tarball and layout"
		} else if pyImage {
			title = "Python OCI builds with rules_python and rules_img"
			workspace = "packages a Python executable and its runfiles as an OCI image, layout and tarball"
		}
	} else if projects[0].name == goImageProject.name {
		title = "Multi-platform Go OCI builds with Bazel 9"
		inputs = "Both tools use the [same fixture](../integration/image_test.go) with upstream rules_go 0.65.0 and rules_img 0.3.28."
		workspace = "cross-compiles a collector for Linux AMD64 and ARM64 and builds its OCI index, layout and tarball"
	} else if projects[0].name == otelProject.name {
		title = "OpenTelemetry Go exporter with Bazel 9"
		inputs = "Both tools use the [same fixture](../integration/otel_test.go) with upstream Gazelle, rules_go 0.65.0 and Go 1.27.4."
		workspace = "builds an observability library and the upstream OTLP/HTTP exporter"
	} else if goTool {
		title = "Go OpenAPI generator with rules_go and Bazel 9"
		inputs = "Both tools build the [same fixture](../integration/go_sdk_test.go) with upstream rules_go 0.65.0 and Go 1.27.4."
		workspace = "builds a Go library, an execution-configured binary and its generated schema"
	} else if descriptors {
		title = "OR-Tools schema generation with Protobuf 36.2 and Bazel 9"
		inputs = "Both tools use Protobuf's Starlark rules and prebuilt protoc toolchain."
		workspace = "builds the same descriptor set"
	} else if pyTool {
		title = "OR-Tools Python action tool with Bazel 9"
		inputs = "Both tools use rules_python 2.5.2 and the Protobuf 36.2 toolchain."
		workspace = "builds and runs a Python tool with generated MathOpt bindings"
	} else if pyExec {
		title = "OR-Tools Python executables with Bazel 9"
		inputs = "Both tools use upstream rules_python 2.5.2 and the Protobuf 36.2 compiler toolchain."
		workspace = "builds the MathOpt binary and test with their generated Python bindings"
	} else if pyProto {
		title = "OR-Tools Python bindings with Protobuf 36.2 and Bazel 9"
		inputs = "Both tools use upstream py_proto_library, rules_python and the prebuilt protoc toolchain."
		workspace = "generates Python modules and type stubs and runs a MathOpt consumer"
	} else if projects[0].src == ruffProject.src {
		workspace = "checks the same Python library"
	} else if projects[0].src == lintProject.src {
		title = "ShellCheck and Ruff lint aspects with Bazel 9"
		inputs = "Both tools run the same aspects and upstream SARIF converter."
		workspace = "generates diagnostics for shell and Python sources"
	} else if editSource != nil {
		workspace = "builds the same Python source index"
	}
	fmt.Fprintf(&report, `# %s

%s UTC. Median seconds over %d runs per tool and cache state. Each CLI invocation
%s from the sources pinned in [flake.lock](../flake.lock).
%s The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
`, title, time.Now().UTC().Format("2006-01-02 15:04"), len(results[0][0].faz), workspace, inputs)
	for i, p := range projects {
		for tier, cacheName := range tiers {
			p := p
			if jsLayer && tier != 0 && !cacheName.sameDir {
				p.count-- // products materialized by both tools
			}
			if cacheName.edit != nil && p.translatesLock() {
				p, _ = p.editedLock()
			}
			row := results[i][tier]
			faz, baz := medianSeconds(row.faz), medianSeconds(row.baz)
			precision := 3
			if p.src == ccAPIProject.src || p.usesVenv() || p.src == lintProject.src || metadata {
				precision = 6 // A warm build takes only a few milliseconds.
			}
			fmt.Fprintf(&report, "| %s | %d | %s | %.*f | %.*f | %.2f× |\n", p.name, p.count, cacheName.name, precision, faz, precision, baz, baz/faz)
		}
	}
	report.WriteString(`
## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
`)
	for i, p := range projects {
		for tier, cacheName := range tiers {
			row := results[i][tier]
			fmt.Fprintf(&report, "| %s | %s | %.3f | %.3f | %.3f | %.3f | %.3f |\n", p.name, cacheName.name,
				1000*medianSeconds(row.analysis), 1000*medianSeconds(row.inputs), 1000*medianSeconds(row.execution), 1000*medianSeconds(row.init), 1000*medianSeconds(row.build))
		}
	}
	report.WriteString("\n## Targets\n\n")
	for _, p := range projects {
		fmt.Fprintf(&report, "- %s: `%s`\n", p.name, strings.Join(p.targets, "`, `"))
	}
	report.WriteString("\n## Scope and method\n\n")
	report.WriteString(scope)
	if !modern && editSource == nil {
		report.WriteString(benchmarkMethod)
	}
	saveReport(b, report.String())
}

const generatorScope = `- The full rules workspace from bazelbuild/examples at b3cd192 uses its
  original MODULE.bazel, BUILD files, enum_maker.bzl and Python generator.
  Both tools use the pinned local Python 3 interpreter. Bazel selects it with
  --extra_toolchains=@bazel_tools//tools/python:autodetecting_toolchain,
  --noincompatible_use_python_toolchains and --python_path.
- The seven products are values.h, values.py, both configurations of the
  Python generator, the Python consumer launcher, the C++ object and its
  linked executable. This excludes runfiles,
  compiler dependency files and link parameters.
- Fazel executes six actions cold and restores all six warm. The generator
  produces both source files in one action. Bazel creates launchers internally
  and caches generation, compilation and linking on disk.
`

const flatbuffersScope = `- FlatBuffers 1.11.0 uses the upstream BUILD, build_defs.bzl and sources
  isolated by flake.nix. Its legacy Go toolchains reference a package removed
  in Bazel 7. Both tools build flatc twice: an optimized exec tool for the
  upstream genrules and a fastbuild target binary. The 50 files include both
  compilers, all 46 object files and two generated headers. The comparison
  preserves the exec configuration directory, excluding runfiles, compiler
  dependency files and link parameters. All 50 actions must restore warm.
`

const registryScope = `- The full RE2 2023-09-01 checkout uses its original MODULE.bazel, BUILD files
  and sources. Bazel 7.6.0 and Fazel resolve dependencies from the pinned
  Bazel Central Registry and offline archives. This includes Abseil 20230802.0,
  GoogleTest 1.14.0, Google Benchmark 1.8.2 and Skylib 1.6.1. Neither tool
  downloads during the build.
- Both receive --cxxopt=-include --cxxopt=cstdint because this Abseil release
  uses uintptr_t without including its header under GCC 16.
- The 220 files include static and shared libraries for RE2 and its test
  helpers, 20 tests, regexp_benchmark and all 195 object files, including
  external dependencies.
  Compiler dependency files, link parameters and runfiles are excluded.
- Fazel must execute all 220 actions cold and restore all 220 warm. Fresh
  Fazel caches include archive extraction and patching in cold analysis.
  Warm builds can reuse the verified repository trees.
`

const loggingScope = `- The unmodified bazelbuild/examples b3cd192 project uses a repository alias
  for glog 0.5.0, which in turn depends on gflags 2.2.2. Both tools use the
  pinned offline registry, its patches, and the original glog and gflags macros.
- The 21 products include five headers from glog's Starlark template rule,
  four from gflags' awk genrules, eleven C++ objects and the executable.
  Virtual include symlinks, compiler manifests, runfiles and link parameters
  are excluded. All 21 actions must restore on a warm Fazel build.
`

const upstreamScope = `- RE2: the full root package (//:all), including 20 test binaries, the benchmark
  executable, four libraries in both static and shared form and 53 objects.
- Brotli: the CLI and all four C library targets, including one header-only
  library. The release's separate dictionary filegroup references a missing
  dictionary.bin and is excluded from both builds. We compare all 32 objects.
- Flex: the registry's 2.6.4 source patch and BUILD overlay with rules_cc
  0.0.14 in WORKSPACE mode. Compare 20 objects and both libraries. The CLI
  and its rules_m4 runtime are outside this workload.
- Both Bzlmod examples use complete, unmodified project directories, including
  MODULE.bazel, with Bazel 7.6.0 selected via USE_BAZEL_VERSION. The data
  example imports two CSVs through module extensions and a local override.
  The toolchain example generates a repository from MY_SHELL_BIN_PATH and
  writes the selected shell path. Bazel handles that write internally, so
  the warm disk cache applies only to Fazel for this workload.
- The remaining five workloads use [isolated upstream packages](../flake.nix). Nix copies
  the original BUILD files, macros and sources, retaining only the workspace
  name to avoid fetching unrelated development SDKs. No replacement rules.
- FlatBuffers builds the schema compiler in both target and exec configurations
  and uses its flatbuffer_cc_library macro to generate two headers.
- Bazel's runfiles package produces two rewritten sources, an object and two libraries.
  The rules_nodejs genrule is a small startup and cache baseline, not a Node build.
- Skylib's expand_template rule writes YAML and a header consumed by a C++
  test. Bazel classifies template expansion as internal, so its disk hits
  cover compilation and linking.
- The Bazel examples run four packages of custom Starlark rules. They produce
  checksums, a manifest and text files. Bazel's shell wrapper supplies the
  pinned PATH even to run_shell actions that omit the default environment.
`

const benchmarkMethod = `- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.
`

func medianSeconds(v []time.Duration) float64 {
	slices.Sort(v)
	return (v[(len(v)-1)/2] + v[len(v)/2]).Seconds() / 2
}

func bazelPhases(b *testing.B, name string) (time.Duration, time.Duration) {
	b.Helper()
	f, err := os.Open(name)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		b.Fatal(err)
	}
	defer z.Close()
	var profile struct {
		TraceEvents []struct {
			Cat, Name string
			Ts        int64
		}
	}
	if err := json.NewDecoder(z).Decode(&profile); err != nil {
		b.Fatal(err)
	}
	markers := map[string]int64{}
	for _, e := range profile.TraceEvents {
		if e.Cat == "build phase marker" {
			markers[e.Name] = e.Ts
		}
	}
	start, ok := markers["Initialize command"]
	build := markers["Load, analyze dependencies and build artifacts"]
	end := markers["Complete build"]
	if !ok || build <= start || end <= build {
		b.Fatalf("invalid Bazel phase markers: %v", markers)
	}
	return time.Duration(build-start) * time.Microsecond, time.Duration(end-build) * time.Microsecond
}

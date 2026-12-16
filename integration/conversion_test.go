package integration_test

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"fazel/internal/cache"
)

var conversionProject = project{"double-conversion 3.3.0", "DOUBLE_CONVERSION_SRC", []string{"//:cctest"}, 24}
var modernConversionProject = project{"double-conversion 3.3.0 + rules_cc 0.2.30", "DOUBLE_CONVERSION_9_SRC", []string{"//:cctest"}, 24}
var ccVariantsProject = project{name: "native C++ variants", targets: []string{"//:bundle"}, count: 6}

func TestModernConversion(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := modernConversionProject
	oracle := p.checkout(t)
	install := t.TempDir()
	args := bazel9Args(install, "test", "--dynamic_mode=off", "--test_output=errors")
	run(t, oracle, os.Getenv("BAZEL_9"), append(args, p.buildArgs()...)...)
	want := p.products(t, filepath.Join(oracle, "bazel-bin"))
	p.targets = p.buildArgs()
	dir, local, primed := s.checkProjectCaches(t, p, want)
	out := run(t, dir, s.binary, append([]string{"test", "--cache-dir=" + local}, p.targets...)...)
	if !bytes.Contains(out, []byte("Ran 84 tests.")) {
		t.Fatalf("unexpected cctest result: %s", out)
	}
	t.Run("edit without rule archive", func(t *testing.T) {
		worker := p.checkout(t)
		editConversion(t, worker)
		editConversion(t, oracle)
		run(t, oracle, os.Getenv("BAZEL_9"), append(bazel9Args(install, "build", "--dynamic_mode=off"), p.targets...)...)
		edited := p.products(t, filepath.Join(oracle, "bazel-bin"))
		if edited["cctest"] == want["cctest"] {
			t.Fatal("source edit did not change the binary")
		}
		// The coverage script is a configured dependency of cc_test, but
		// no action needs it in this configuration.
		omitDistFiles(t, "rules_cc-", ".tar.gz")
		remote := httptest.NewServer(cache.Store{Dir: primed}.Handler())
		defer remote.Close()
		st := s.build(t, worker, t.TempDir(), append([]string{"--remote-cache=" + remote.URL}, p.targets...)...)
		if !st.Hit || st.Evaluations != 0 || st.Executed != 3 || st.Restored != 21 {
			t.Fatalf("fresh worker edit: %+v", st)
		}
		compareProducts(t, edited, p.products(t, filepath.Join(worker, "fazel-bin")))
		checkConversion(t, filepath.Join(worker, "fazel-bin"))
	})
	// In a new checkout the default link uses object groups, so there
	// should be no archive or new compilations.
	p = modernConversionProject
	p.count--
	oracle, dir = p.checkout(t), p.checkout(t)
	args = bazel9Args(install, "build", "--dynamic_mode=off", "--jobs=8")
	run(t, oracle, os.Getenv("BAZEL_9"), append(args, p.targets...)...)
	st := s.build(t, dir, local, append([]string{"--repository_disable_download", "--jobs=8"}, p.targets...)...)
	if st.Hit || st.Executed != 1 || st.Restored != 22 {
		t.Fatalf("switching back to object groups: %+v", st)
	}
	compareProducts(t, p.products(t, filepath.Join(oracle, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
	checkConversion(t, filepath.Join(dir, "fazel-bin"))
}

func BenchmarkConversion9(b *testing.B) {
	benchmarkProjects(b, []project{modernConversionProject}, `- Reproduce with `+"`./scripts/benchmark.sh --conversion9 3`"+`. Nix adds the
  [module manifest](../integration/cc9/MODULE.bazel) to double-conversion v3.3.0.
  Both tools run the original BUILD through rules_cc 0.2.30, including the
  Starlark cc_library and cc_test implementations. Disabling supports_start_end_lib
  makes the link consume a static archive. Verification runs all 84 tests.
- Cold starts with empty action caches. Same checkout and source edit reuse
  the original workspace. Fresh checkout uses the warm disk cache. Fresh
  worker uses a new local cache and a separately seeded loopback HTTP cache
  for each tool. Both tools restore 24 actions from HTTP.
- Inlining the offset in cached-powers.cc reruns one compile, the archive
  and the final link. Both tools reuse the other 21 objects.
- Both use eight jobs and offline dependencies. Bazel 9.3.3 uses batch mode,
  local execution, --dynamic_mode=off and a pre-extracted installation.
  Tool order alternates by round. Source copying and verification are untimed.
`)
}

func editCCAPI(t testing.TB, dir string) {
	t.Helper()
	// Change the machine code without changing main's expected exit status.
	editArchiveSource(t, filepath.Join(dir, "examples/my_c_archive/foo.c"),
		"return 42;", "volatile int n = 42; return n;")
}

func BenchmarkCCAPI(b *testing.B) {
	benchmarkProjects(b, []project{ccAPIProject}, `- Reproduce with `+"`./scripts/benchmark.sh --ccapi 3`"+`. Nix uses the pinned
  registry to fetch rules_cc 0.0.14 and bazel_skylib 1.6.1. A standalone
  WORKSPACE loads the original my_c_compile and my_c_archive packages.
- Both Starlark rules call cc_common.configure_features. The custom
  compile produces object.o. The archive rule combines archive.a with
  a native cc_library through CcInfo. A native cc_binary links main.
  The comparison includes all three objects, the archive and the executable.
  Each executable must exit successfully outside the timed interval.
- Cold starts with empty action caches. Same checkout and source edit reuse
  the cold workspace. Fresh checkout uses the warm disk cache. Fresh worker
  uses a new local cache and a separately seeded loopback HTTP server for
  each tool. Both restore all five actions from HTTP.
- The edit makes foo.c read its result from a volatile local. The custom
  compile, archive and final link rerun; both native objects are reused.
- Both tools use eight jobs, offline dependencies and Nix GCC. Bazel 7.6.0
  runs in batch mode with --dynamic_mode=off, local execution and a
  pre-extracted installation. Tool order alternates by round.
`)
}

func editConversion(t testing.TB, dir string) {
	t.Helper()
	// Fold the local offset variable into the index calculation.
	editArchiveSource(t, filepath.Join(dir, "double-conversion/cached-powers.cc"),
		"  int foo = kCachedPowersOffset;\n  int index =\n      (foo +", "  int index =\n      (kCachedPowersOffset +")
}

func editArchiveSource(t testing.TB, path, before, after string) {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(src, []byte(before)) != 1 {
		t.Fatalf("unexpected upstream source in %s", path)
	}
	if err := os.WriteFile(path, bytes.Replace(src, []byte(before), []byte(after), 1), 0644); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkConversion(b *testing.B) {
	benchmarkProjects(b, []project{conversionProject}, `- Reproduce with `+"`./scripts/benchmark.sh --conversion 3`"+`. Both tools use eight jobs,
  Nix GCC, Bazel's fastbuild defaults and `+"`--features=-supports_start_end_lib`"+`.
  The original rules_cc targets produce 22 PIC objects, libdouble-conversion.a
  and cctest. All 84 tests run after every build, outside the timer.
- Cold uses empty action caches. Same checkout and the source edit reuse
  the cold checkout and outputs. Fresh checkout has only the warm disk cache.
  Fresh worker has an empty local cache and a loopback HTTP cache seeded
  independently for each tool. Both tools restore all 24 actions there.
- The edit inlines the offset in cached-powers.cc. One compile, the archive
  and the link rerun; the other 21 object files are reused.
- Bazel 7.6.0 runs in batch mode with --dynamic_mode=off, local execution
  and a pre-extracted installation. Both tools use offline dependencies.
  Tool order alternates by round. Source copying and verification are untimed.
`)
}

func checkConversion(t testing.TB, bin string) {
	t.Helper()
	if out := run(t, bin, filepath.Join(bin, "cctest")); string(out) != "Ran 84 tests.\n" {
		t.Fatalf("unexpected cctest result: %s", out)
	}
}

func (s suite) checkConversionCache(t *testing.T, local string, want map[string]fingerprint) {
	p := conversionProject
	server := httptest.NewServer(cache.Store{Dir: local}.Handler())
	defer server.Close()
	dir := p.checkout(t)
	st := s.build(t, dir, t.TempDir(), append([]string{"--remote-cache=" + server.URL}, p.buildArgs()...)...)
	if !st.Hit || st.Evaluations != 0 || st.Executed != 0 || st.Restored != p.actions() {
		t.Fatalf("incomplete HTTP restore: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	checkConversion(t, filepath.Join(dir, "fazel-bin"))
	t.Logf("HTTP worker: %d restores, 84 tests passed", st.Restored)

	// Restore the toolchain default against the archive build's cache.
	// The object actions are identical; the link graph and ELF are not.
	p.count--
	dir = p.checkout(t)
	ref := s.bazel(t, p.checkout(t), append([]string{"--dynamic_mode=off"}, p.targets...)...)
	st = s.build(t, dir, local, p.targets...)
	if st.Hit || st.Executed != 1 || st.Restored != 22 {
		t.Fatalf("switching back to object groups: %+v", st)
	}
	compareProducts(t, p.products(t, ref), p.products(t, filepath.Join(dir, "fazel-bin")))
	t.Log("default link: reused 22 objects and relinked once")
}

// Both the Starlark compile and the native caller must use the new symbol
// when the compiler changes in place, even with an unchanged search path.
func TestCCToolReplacement(t *testing.T) {
	s := setup(t)
	dir, local, tools := ccAPIProject.checkout(t), t.TempDir(), t.TempDir()
	path := os.Getenv("FAZEL_TOOL_PATH")
	t.Setenv("FAZEL_TOOL_PATH", tools+":"+path)
	wrap := func(name, arg string) {
		t.Helper()
		script := "#!" + os.Getenv("BAZEL_SH") + "\nexport PATH=" + path + "\nexec " + name + " " + arg + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(tools, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	wrap("ar", "")
	for _, symbol := range []string{"first", "second"} {
		wrap("gcc", "-Dfoo="+symbol)
		s.build(t, dir, local, ccAPIProject.buildArgs()...)
		bin := filepath.Join(dir, "fazel-bin/examples/my_c_archive/main")
		run(t, dir, bin)
		if !bytes.Contains(run(t, dir, "nm", bin), []byte(" T "+symbol+"\n")) {
			t.Fatalf("expected rebuilt executable to define %s", symbol)
		}
	}
	// Replacing only ar must rerun the archive. Its output is identical,
	// so no compilation or relinking is necessary.
	wrap("ar", " ")
	if st := s.build(t, dir, local, ccAPIProject.buildArgs()...); st.Executed != 1 || st.Restored != 4 {
		t.Fatalf("archiver replacement: %+v", st)
	}
}

func TestModernCC(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p := project{"rules_cc 0.2.30", "CC_API_9_SRC", []string{
		"--repository_disable_download", "//examples/my_c_compile:foo", "//examples/my_c_archive:bar",
		"//examples/my_c_archive:main", "//:compiler", "//:plain", "//cc/private/rules_impl:catalog", "//:client",
	}, 14}
	oracle := p.checkout(t)
	args := bazel9Args(t.TempDir(), "build", "--dynamic_mode=off")
	build := func(flags ...string) map[string]fingerprint {
		t.Helper()
		run(t, oracle, os.Getenv("BAZEL_9"), append(append(args, flags...), p.targets...)...)
		return p.products(t, filepath.Join(oracle, "bazel-bin"))
	}
	dir, local, _ := s.checkProjectCaches(t, p, build())
	const main = "examples/my_c_archive/main"
	run(t, dir, "fazel-bin/"+main)
	// Both sources receive all headers. Only file.cc reads internal.h.
	for _, root := range []string{oracle, dir} {
		editArchiveSource(t, filepath.Join(root, "internal.h"), "value = 42", "value = 19")
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 1 || st.Restored != p.actions()-1 {
		t.Fatalf("transitive header edit: %+v", st)
	}
	compareProducts(t, build(), p.products(t, filepath.Join(dir, "fazel-bin")))
	// Changing linkopts must not invalidate the object or the static archive.
	for _, root := range []string{oracle, dir} {
		buildFile := filepath.Join(root, "examples/my_c_archive/BUILD")
		editArchiveSource(t, buildFile, `name = "bar",`, `name = "bar", linkopts = ["-Wl,--defsym,exported=9"],`)
		// Protobuf uses integer booleans in cc_binary. The upstream
		// initializer and rule implementation must both see bools.
		editArchiveSource(t, buildFile, `name = "main",`, `name = "main", linkstatic = 1, linkshared = 0,`)
	}
	if st := s.build(t, dir, local, p.targets...); st.Hit || st.Executed != 2 || st.Restored != p.actions()-2 {
		t.Fatalf("link option edit: %+v", st)
	}
	compareProducts(t, build(), p.products(t, filepath.Join(dir, "fazel-bin")))
	p.count += 4 // opt adds two client objects, a bar object and the PIC archive.
	flags := []string{"-c", "opt", "--features=-random_seed", "--features=treat_warnings_as_errors", "--cxxopt=-DVALUE=1"}
	want := build(flags...)
	if st := s.build(t, dir, local, append(flags, p.targets...)...); st.Hit || st.Executed != p.actions() {
		t.Fatalf("changed configuration: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	for _, root := range []string{oracle, dir} {
		editArchiveSource(t, filepath.Join(root, "cc/action_names.bzl"), `C_COMPILE_ACTION_NAME = "c-compile"`, `C_COMPILE_ACTION_NAME = "custom-compile"`)
	}
	changed := build(flags...)
	const catalog = "cc/private/rules_impl/catalog.txt"
	if changed[catalog] == want[catalog] {
		t.Fatal("upstream action name edit did not change the catalog")
	}
	if st := s.build(t, dir, local, append(flags, p.targets...)...); st.Hit || st.Executed != 1 || st.Restored != p.actions()-1 {
		t.Fatalf("action name edit: %+v", st)
	}
	compareProducts(t, changed, p.products(t, filepath.Join(dir, "fazel-bin")))
	// The default build excludes both implicit outputs. Requesting them
	// directly reuses main and its full compilation and link closure.
	p.targets = append(p.targets, "//examples/my_c_archive:main.stripped", "//examples/my_c_archive:main.dwp")
	p.count += 2
	if st := s.build(t, dir, local, append(flags, p.targets...)...); st.Executed != 2 || st.Restored != p.actions()-2 {
		t.Fatalf("implicit outputs: %+v", st)
	}
	compareProducts(t, build(flags...), p.products(t, filepath.Join(dir, "fazel-bin")))
	run(t, dir, "fazel-bin/"+main+".stripped")
	// rules_cc checks implied features after configuring the local toolchain.
	for _, command := range []*exec.Cmd{
		exec.CommandContext(t.Context(), os.Getenv("BAZEL_9"), append(args, "--features=-strip_debug_symbols", "//:compiler")...),
		exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "--repository_disable_download", "--features=-strip_debug_symbols", "//:compiler"),
	} {
		command.Dir = dir
		if command.Path == os.Getenv("BAZEL_9") {
			command.Dir = oracle
		}
		if log, err := command.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("unconditionally implies feature 'strip_debug_symbols'")) {
			t.Fatalf("expected a GCC strip feature conflict: %v %s", err, log)
		}
	}
	editArchiveSource(t, filepath.Join(dir, "examples/my_c_archive/BUILD"), "linkstatic = 1", "linkstatic = 2")
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--repository_disable_download", "--cache-dir="+local, "//examples/my_c_archive:main")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("linkstatic")) || !bytes.Contains(log, []byte("2 (int)")) {
		t.Fatalf("expected invalid linkstatic: %v %s", err, log)
	}
	// SKIP_ANALYSIS_TIME_FILETYPE_CHECK permits the filegroup's outputs,
	// but a direct file label still has to satisfy the extension list.
	editArchiveSource(t, filepath.Join(dir, "BUILD"), `deps = [":headers"]`, `deps = ["public.h"]`)
	cmd = exec.CommandContext(t.Context(), s.binary, "build", "--repository_disable_download", "--cache-dir="+local, "//:compiler")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("public.h requires a file matching [.ld]")) {
		t.Fatalf("expected invalid direct dependency: %v %s", err, log)
	}
	// The same public API checks its caller when given a private parameter.
	editArchiveSource(t, filepath.Join(dir, "headers.bzl"), "headers = depset(ctx.files.public)", "dependent_cc_compilation_contexts = []")
	cmd = exec.CommandContext(t.Context(), s.binary, "build", "--repository_disable_download", "--cache-dir="+local, "//:base")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("headers.bzl cannot use private API")) {
		t.Fatalf("expected a private API error for the caller: %v %s", err, log)
	}
}

// Like cc_library, each target asks for both runtime dependencies and
// runtime compiler flags. A missing optional toolchain scans all registrations.
func BenchmarkCCRuntimeAnalysis(b *testing.B) {
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	s := setup(b)
	p := project{"rules_cc runtime lookup", "CC_API_9_SRC", []string{"--repository_disable_download", "//:reports"}, 256}
	dir := p.checkout(b)
	build := filepath.Join(dir, "BUILD")
	src, err := os.ReadFile(build)
	if err != nil {
		b.Fatal(err)
	}
	src = fmt.Appendf(src, `
reports = ["report_%%d" %% i for i in range(%d)]
[flags(name = name, defines = ["NAME=" + name]) for name in reports]
filegroup(name = "reports", srcs = reports)
`, p.count)
	if err := os.WriteFile(build, src, 0644); err != nil {
		b.Fatal(err)
	}
	run(b, dir, os.Getenv("BAZEL_9"), bazel9Args(b.TempDir(), "build", p.targets...)...)
	want := p.products(b, filepath.Join(dir, "bazel-bin"))
	caches := map[string]string{}
	for _, binary := range []string{s.binary, os.Getenv("FAZEL_BENCHMARK_BASELINE")} {
		if binary == "" {
			continue
		}
		caches[binary] = b.TempDir()
		suite{binary: binary}.build(b, dir, caches[binary], p.targets...)
		compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
	}
	benchmarkAnalysis(b, s, func(tool suite, sample int) int64 {
		// Retain the repositories, compiled modules and action cache.
		if err := os.WriteFile(build, fmt.Appendf(src, "# edit %d\n", sample), 0644); err != nil {
			b.Fatal(err)
		}
		st := tool.build(b, dir, caches[tool.binary], p.targets...)
		if st.Hit || st.Evaluations == 0 || st.Executed != 0 || st.Restored != p.count {
			b.Fatalf("expected reanalysis with all actions cached: %+v", st)
		}
		compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
		return st.Analysis
	})
}

// Flatten a single merged linking context with shared dependencies at
// every level. Compare the entire ordered owner list with Bazel 7.
func BenchmarkLinkerInputAnalysis(b *testing.B) {
	s := setup(b)
	dir := b.TempDir()
	writeWorkspace(b, dir, map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":defs.bzl", "report")
[cc_library(name="node%d" % i, deps=[":node%d" % ((i-1)//2)] if i else []) for i in range(4095)]
report(name="report", deps=[":node%d" % i for i in range(2047,4095)])`,
		"defs.bzl": `def _report(ctx):
    merged = cc_common.merge_cc_infos(cc_infos=[dep[CcInfo] for dep in ctx.attr.deps])
    out = ctx.actions.declare_file("report.txt")
    ctx.actions.write(out, "\n".join([x.owner.name for x in merged.linking_context.linker_inputs.to_list()]))
    return [DefaultInfo(files=depset([out]))]
report = rule(implementation=_report, attrs={"deps":attr.label_list()})`,
	})
	run(b, dir, "bazel", bazelArgs(b.TempDir(), true, "//:report")...)
	p := project{name: "4,095 native linker inputs", count: 1}
	want := p.products(b, filepath.Join(dir, "bazel-bin"))
	benchmarkAnalysis(b, s, func(tool suite, _ int) int64 {
		st := tool.build(b, dir, b.TempDir(), "//:report")
		if st.Hit || st.Executed != 1 {
			b.Fatalf("expected cold analysis and one report: %+v", st)
		}
		compareProducts(b, want, p.products(b, filepath.Join(dir, "fazel-bin")))
		return st.Analysis
	})
}

// Inspect every variant but consume only the PIC archive and dynamic link.
// The non-PIC objects and archive must stay deferred in optimized builds.
// A header consumer should not build or link double-conversion's objects.
// Exercise both native -> Starlark inspection and Starlark -> native compile.
func TestAdditionalLinkerInputs(t *testing.T) {
	s := setup(t)
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"WORKSPACE": "",
			"3rdparty/ocp/BUILD.bazel": `load(":forward.bzl", "forward")
genrule(name = "script", srcs = ["flags.in"], outs = ["flags.rsp"], cmd = "cp $< $@")
cc_library(name = "api", additional_linker_inputs = [":script"], linkopts = ["@$(location :script)"])
forward(name = "forwarded", dep = ":api")
cc_binary(name = "app", srcs = ["main.cc"], deps = [":forwarded"],
          additional_linker_inputs = ["direct.rsp"], linkopts = ["@$(location direct.rsp)"])`,
			"3rdparty/ocp/forward.bzl": `def _forward(ctx):
    inputs = ctx.attr.dep[CcInfo].linking_context.linker_inputs.to_list()
    item = inputs[0]
    extra = cc_common.create_linker_input(owner = ctx.label, user_link_flags = item.user_link_flags,
                                          additional_inputs = depset(item.additional_inputs))
    return [CcInfo(linking_context = cc_common.create_linking_context(linker_inputs = depset([extra])))]
forward = rule(implementation = _forward, attrs = {"dep": attr.label(providers = [CcInfo])})`,
			"3rdparty/ocp/main.cc":    "int main() { return 0; }\n",
			"3rdparty/ocp/direct.rsp": "-Wl,--defsym,direct=10\n",
			"3rdparty/ocp/flags.in":   "-Wl,--defsym,from_lib=11\n",
		})
		return dir
	}
	p := project{name: "additional linker inputs", targets: []string{"//3rdparty/ocp:app"}, count: 3}
	oracle, dir, cache, root := checkout(), checkout(), t.TempDir(), t.TempDir()
	build := func() map[string]fingerprint {
		run(t, oracle, "bazel", bazelArgs(root, true, p.targets...)...)
		return p.products(t, filepath.Join(oracle, "bazel-bin"))
	}
	want := build()
	s.build(t, dir, cache, p.targets...)
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	for _, d := range []string{dir, oracle} {
		editArchiveSource(t, filepath.Join(d, "3rdparty/ocp/flags.in"), "from_lib=11", "from_lib=12")
	}
	edited := build()
	if want["3rdparty/ocp/app"] == edited["3rdparty/ocp/app"] {
		t.Fatal("linker input did not affect the executable")
	}
	if st := s.build(t, dir, cache, p.targets...); !st.Hit || st.Executed != 2 || st.Restored != 1 {
		t.Fatalf("expected only the linker input and executable to rerun: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

func TestCCCompilationContext(t *testing.T) {
	s := setup(t)
	checkout := func() string {
		dir := conversionProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"client/BUILD": `load(":headers.bzl", "headers")
cc_library(name="base", hdrs=["base.h"], include_prefix="exported", defines=["BASE=5"], includes=["inc"],
           local_defines=["BASE_PRIVATE"], deps=["//:double-conversion"])
cc_library(name="api", hdrs=["api.h"], textual_hdrs=["detail.h"], srcs=["private.h"],
           defines=["API=6"], local_defines=["PRIVATE"], includes=["public"], deps=[":base"])
headers(name="export", dep=":api", extra="config/options.h")
cc_binary(name="main", srcs=["main.cc"], deps=[":export"])`,
			"client/headers.bzl": `def _impl(ctx):
    dep = ctx.attr.dep[CcInfo].compilation_context
    own = cc_common.create_compilation_context(
        headers=depset([ctx.file.extra]), includes=depset(["client/config"]),
        defines=depset(["EXTRA=7"]), local_defines=depset(["HIDDEN"]))
    merged = cc_common.merge_cc_infos(direct_cc_infos=[CcInfo(compilation_context=dep)],
                                      cc_infos=[CcInfo(compilation_context=own)])
    lines = []
    for c in [dep, own, merged.compilation_context]:
        lines.append(type(c))
        for files in [c.headers.to_list(), c.direct_headers, c.direct_public_headers,
                      c.direct_private_headers, c.direct_textual_headers]:
            lines.append(str([f.path for f in files]))
        for values in [c.defines, c.local_defines, c.includes, c.quote_includes, c.system_includes]:
            lines.append(str(values.to_list()))
    report = ctx.actions.declare_file("headers.txt")
    ctx.actions.write(report, "\n".join(lines))
    header = [f for f in dep.headers.to_list() if f.path.endswith("/exported/base.h")][0]
    copy = ctx.actions.declare_file("copied.h")
    ctx.actions.run_shell(inputs=[header], outputs=[copy], use_default_shell_env=True,
                          command="cat %s > %s" % (header.path, copy.path))
    return [merged, DefaultInfo(files=depset([report, copy]))]
headers = rule(implementation=_impl, attrs={"dep": attr.label(providers=[CcInfo]), "extra": attr.label(allow_single_file=True)})`,
			"client/base.h": "#define OFFSET 1\n", "client/api.h": "", "client/detail.h": "", "client/private.h": "",
			"client/config/options.h": "#define TOTAL (BASE + API + EXTRA)\n",
			"client/main.cc": `#include "double-conversion/double-conversion.h"
#include <exported/base.h>
#include <options.h>
#if defined(BASE_PRIVATE) || defined(PRIVATE) || defined(HIDDEN)
#error local defines escaped their compilation context
#endif
int main() { return TOTAL + OFFSET != 19; }`,
		})
		return dir
	}
	p := project{name: "C++ header consumer", targets: []string{"//client:export", "//client:main"}, count: 4}
	want := p.products(t, s.bazel(t, checkout(), p.targets...))
	dir := checkout()
	s.build(t, dir, t.TempDir(), p.targets...)
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	run(t, dir, "fazel-bin/client/main")
}

func TestCCLibraryVariants(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":pack.bzl", "pack")
pack(name="bundle", dep="//math_lib:sum")`,
		"math_lib/BUILD":  `cc_library(name="sum", srcs=["sum.cc"], visibility=["//visibility:public"])`,
		"math_lib/sum.cc": `int sum(int a, int b) { return a+b; }`,
		"pack.bzl": `def _pack(ctx):
    (item,) = ctx.attr.dep[CcInfo].linking_context.linker_inputs.to_list()
    (lib,) = item.libraries
    variants = [lib.static_library, lib.pic_static_library, lib.dynamic_library, lib.resolved_symlink_dynamic_library]
    report = ctx.actions.declare_file("variants.json")
    ctx.actions.write(report, json.encode([type(lib), [f.short_path if f else None for f in variants],
                                           [f.short_path for f in lib.objects], [f.short_path for f in lib.pic_objects]]))
    out = ctx.actions.declare_file("bundle.bin")
    selected = [lib.pic_static_library, lib.dynamic_library]
    ctx.actions.run_shell(inputs=selected, outputs=[out], use_default_shell_env=True,
                          command="cat %s %s > %s" % (selected[0].path, selected[1].path, out.path))
    return [DefaultInfo(files=depset([report, out]))]
pack = rule(implementation=_pack, attrs={"dep":attr.label(providers=[CcInfo])})`,
	}
	p := ccVariantsProject
	for _, mode := range []string{"fastbuild", "opt"} {
		oracle, dir := t.TempDir(), t.TempDir()
		writeWorkspace(t, oracle, files)
		writeWorkspace(t, dir, files)
		args := append([]string{"-c", mode}, p.targets...)
		want := p.products(t, s.bazel(t, oracle, args...))
		s.build(t, dir, t.TempDir(), args...)
		compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	}
}

func TestCCFeatures(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `load(":flags.bzl", "flags", "link_only")
package(features=["-supports_start_end_lib", "-default_compile_flags", "-header_modules"])
flags(name="flags", features=["default_compile_flags", "treat_warnings_as_errors", "-use_header_modules"])
cc_library(name="init", srcs=["init.cc"], alwayslink=True, features=["default_compile_flags"],
           defines=["INIT_INTERNAL"], linkopts=["-lm"])
link_only(name="forward", dep=":init")
link_only(name="repacked", dep=":init", repack=True)
cc_binary(name="archive", srcs=["main.cc"], deps=[":forward"], features=["-use_header_modules"])
cc_binary(name="group", srcs=["main.cc"], deps=[":repacked"], features=["supports_start_end_lib"])`,
		"flags.bzl": `CPP = Label("@bazel_tools//tools/cpp:toolchain_type")
def _forward(ctx):
    link = ctx.attr.dep[CcInfo].linking_context
    (item,) = link.linker_inputs.to_list()
    (lib,) = item.libraries
    if item.owner != ctx.attr.dep.label or item.user_link_flags != ["-lm"] or not lib.alwayslink or lib.static_library.basename != "libinit.lo":
        fail("incorrect native linker input: %s" % item)
    # Repeating an input deduplicates it, but separately declared flags
    # must survive even when owner and text are identical.
    a = cc_common.create_linker_input(owner=ctx.label, user_link_flags=["-lm"])
    b = cc_common.create_linker_input(owner=ctx.label, user_link_flags=depset(["-lm"]))
    extra = depset([a, a, b], order="topological")
    if type(a) != "LinkerInput" or a == b or len(extra.to_list()) != 2:
        fail("incorrect linker flag identity")
    own = CcInfo(linking_context=cc_common.create_linking_context(linker_inputs=extra))
    if ctx.attr.repack:
        link = cc_common.create_linking_context(linker_inputs=link.linker_inputs)
    return [cc_common.merge_cc_infos(direct_cc_infos=[own], cc_infos=[CcInfo(linking_context=link)])]
link_only = rule(implementation=_forward, attrs={"dep": attr.label(providers=[CcInfo]), "repack": attr.bool()})
def _impl(ctx):
    tc = ctx.toolchains[CPP]
    cc = getattr(tc, "cc", tc)
    config = cc_common.configure_features(
        ctx=ctx, cc_toolchain=cc, requested_features=ctx.features,
        unsupported_features=ctx.disabled_features + ["random_seed"])
    variables = cc_common.create_compile_variables(
        cc_toolchain=cc, feature_configuration=config, use_pic=True,
        source_file="main.cc", output_file="main.o",
        preprocessor_defines=depset(["CLIENT=2", "FEATURE"]),
        include_directories=depset(["one", "two"], transitive=[depset(["two", "three"])]),
        quote_include_directories=depset(["quoted"]), system_include_directories=depset(["sys"]),
        user_compile_flags=ctx.fragments.cpp.cxxopts)
    flags = cc_common.get_memory_inefficient_command_line(
        feature_configuration=config, action_name="c++-compile", variables=variables)
    enabled = [name for name in ["default_compile_flags", "supports_start_end_lib", "opt", "pic", "random_seed", "treat_warnings_as_errors", "strip_debug_symbols"]
               if cc_common.is_enabled(feature_configuration=config, feature_name=name)]
    out = ctx.actions.declare_file("flags.txt")
    ctx.actions.write(out, str([sorted(ctx.features), sorted(ctx.disabled_features), enabled, flags]))
    return [DefaultInfo(files=depset([out]))]
flags = rule(implementation=_impl, fragments=["cpp"], toolchains=[CPP])`,
		"tools/esp32/testdata/BUILD": `load(":smoke.bzl", "smoke")
package(features=["-strip_debug_symbols"])
smoke(name="toolchain_smoke")
smoke(name="override", features=["strip_debug_symbols"])
cc_binary(name="local", srcs=["local.cc"])`,
		"tools/esp32/testdata/smoke.bzl": `def _impl(ctx):
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.write(out, str([sorted(ctx.features), sorted(ctx.disabled_features)]))
    return [DefaultInfo(files=depset([out]))]
smoke = rule(implementation=_impl)`,
		"tools/esp32/testdata/local.cc": "int main() { return 0; }",
		"init.cc":                       `extern int value; struct Init { Init() { value = 42; } } init;`,
		"main.cc": `#ifdef INIT_INTERNAL
#error compilation flags leaked through link-only provider
#endif
int value; int main() { return value != 42; }`,
	}
	local := t.TempDir()
	for _, flags := range [][]string{nil, {"--features=-supports_start_end_lib", "--features=-default_compile_flags"}} {
		dir, oracle := t.TempDir(), t.TempDir()
		writeWorkspace(t, dir, files)
		writeWorkspace(t, oracle, files)
		args := append(flags, "-c", "opt", "--cxxopt=-DCLIENT=1", "//:archive", "//:group", "//:flags",
			"//tools/esp32/testdata:toolchain_smoke", "//tools/esp32/testdata:override")
		root := s.bazel(t, oracle, append([]string{"--dynamic_mode=off"}, args...)...)
		s.build(t, dir, local, args...)
		p := project{name: "C++ features", count: 9}
		bin := filepath.Join(dir, "fazel-bin")
		compareProducts(t, p.products(t, root), p.products(t, bin))
		for _, name := range []string{"archive", "group"} {
			run(t, dir, filepath.Join(bin, name))
		}
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+local, "//tools/esp32/testdata:local")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte("unconditionally implies feature")) {
			t.Fatalf("expected a local GCC feature conflict: %v %s", err, log)
		}
	}
}

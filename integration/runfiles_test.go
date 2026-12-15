package integration_test

import (
	"bytes"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fazel/internal/cache"
)

func (s suite) checkRulePrograms(t *testing.T, dir, ref, cacheDir string) {
	t.Helper()
	launch := func(target string) []byte {
		t.Helper()
		return run(t, dir, s.binary, "run", "--cache-dir", cacheDir, "--shell_executable="+os.Getenv("EXAMPLES_SHELL"), target)
	}
	data, err := os.ReadFile(filepath.Join(dir, "runfiles/data.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"//runfiles:e", "//runfiles:bin"} {
		if got := launch(label); !bytes.Equal(got, data) {
			t.Fatalf("%s: expected %q, got %q", label, data, got)
		}
	}
	fortunes, err := os.ReadFile(filepath.Join(ref, "executable/bazel_haikus.fortunes"))
	if err != nil {
		t.Fatal(err)
	}
	if got := launch("//executable:bazel_haikus"); bytes.Count(got, []byte("\n")) != 3 || !bytes.Contains(fortunes, got) {
		t.Fatalf("expected a three-line fortune, got %q", got)
	}
	if got := launch("//expand_template:hello"); !bytes.Equal(got, run(t, dir, filepath.Join(ref, "expand_template/hello"))) {
		t.Fatalf("unexpected C++ program output: %q", got)
	}
	run(t, dir, s.binary, "test", "--cache-dir", cacheDir, "//test_rule:all")
	// Editing a runfile must affect the test even if its script is cached.
	f, err := os.OpenFile(filepath.Join(dir, "test_rule/BUILD"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(append(bytes.Repeat([]byte("#"), 81), '\n'))
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	cmd := exec.CommandContext(t.Context(), s.binary, "test", "--cache-dir", cacheDir, "//test_rule:80columns")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, bytes.Repeat([]byte("#"), 81)) {
		t.Fatalf("expected long-line failure: %v: %s", err, log)
	}
}

func TestRunfiles(t *testing.T) {
	s := setup(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"WORKSPACE": `workspace(name = "demo")`,
		"defs.bzl": `def _split(ctx):
    default = ctx.actions.declare_file("default.txt")
    data = ctx.actions.declare_file("data.txt")
    other = ctx.actions.declare_file("other.txt")
    for f in [default, data, other]:
        ctx.actions.write(f, f.basename)
    extra = ctx.actions.declare_file("extra.txt")
    ctx.actions.write(extra, "linked")
    links = ctx.runfiles(symlinks={"resources/msg": extra}, root_symlinks={"alias": extra})
    return DefaultInfo(
        files=depset([default]),
        data_runfiles=ctx.runfiles(symlinks=links.symlinks, root_symlinks=links.root_symlinks).merge(ctx.runfiles(files=[data])),
        default_runfiles=ctx.runfiles(files=[other]),
    )
split = rule(implementation=_split)

def _collect(ctx):
    out = ctx.actions.declare_file("collected")
    lines = []
    for data, default in [(True, False), (False, True), (True, True)]:
        rf = ctx.runfiles(collect_data=data, collect_default=default)
        lines.append(str([f.basename for f in rf.files.to_list()]))
        lines.append(str([s.path for s in rf.symlinks.to_list()]))
    ctx.actions.write(out, "\n".join(lines))
    return DefaultInfo(files=depset([out]))
collect = rule(implementation=_collect, attrs={
    "srcs": attr.label_list(allow_files=True),
    "deps": attr.label_list(),
    "data": attr.label_list(allow_files=True),
})

def _env_test(ctx):
    exe = ctx.outputs.executable
    script = "#!` + bash + `\nset -eu\ntest \"$FIXED\" = declared\necho \"inherited=$FAZEL_ENV_TEST\"\n"
    if ctx.label.name == "env":
        script += """
test "$TEST_TOTAL_SHARDS" = %d
touch "$TEST_SHARD_STATUS_FILE"
echo "shard=$TEST_SHARD_INDEX"
""" % ctx.attr.shard_count
    ctx.actions.write(exe, script, is_executable=True)
    provider = RunEnvironmentInfo if ctx.label.name == "program" else testing.TestEnvironment
    env = {"FIXED": "declared", "FAZEL_ENV_TEST": "fallback"}
    info = provider(environment=env, inherited_environment=("FAZEL_ENV_TEST",))
    env["FIXED"] = "changed"
    return [
        DefaultInfo(executable=exe),
        info,
    ]
env_test = rule(implementation=_env_test, test=True)
env_binary = rule(implementation=_env_test, executable=True)`,
		"BUILD": `load(":defs.bzl", "split", "env_test", "env_binary", "collect")
split(name="dep")
collect(name="inherit", srcs=["read.sh", ":text"], deps=[":dep"], data=["lib.sh"])
env_test(name="env", shard_count=select({"//conditions:default": 2}))
env_binary(name="program")
genrule(name="text", outs=["out.txt"], cmd="echo answer > $@")
sh_library(name="lib", srcs=["lib.sh"], data=[":text"])
sh_binary(name="reader", srcs=["read.sh"], deps=[":lib"])
sh_test(name="unaware", srcs=["read.sh"], deps=[":lib"], shard_count=2)
genrule(name="locations", srcs=["@assets//texts:message"], outs=["paths"],
    cmd="echo $(rootpath @assets//texts:message) $(rlocationpath @assets//texts:message) > $@")
sh_test(name="read_test", srcs=["check.sh"], data=[":dep", ":reader", ":locations", ":inherit", "@assets//texts:message", "@assets//texts:input.txt"],
    args=["$(location :dep)", "$(execpath :dep)", "$(rlocationpath :dep)"])
test_suite(name="suite", tests=[":read_test", ":env"])`,
		"vendor/WORKSPACE":    `workspace(name="assets")`,
		"vendor/MODULE.bazel": `module(name="assets")`,
		"vendor/BUILD":        ``,
		"vendor/defs.bzl": `def message():
    native.genrule(name="message", srcs=native.glob(["*.txt"]), outs=["message.txt"], cmd="tr a-z A-Z < $< > $@", visibility=["//visibility:public"])`,
		"vendor/texts/BUILD": `load("//:defs.bzl", "message")
exports_files(["input.txt"])
message()`,
		"vendor/texts/input.txt": "external\n",
		"lib.sh":                 "read_text() { cat out.txt; }\n",
		"read.sh":                "#!" + bash + "\nset -eu\nsource lib.sh\nread_text\n",
		"check.sh": "#!" + bash + `
set -eu
test "$TEST_SRCDIR/$TEST_WORKSPACE" -ef .
test "$1" = ./default.txt
test "$2" = bazel-out/k8-fastbuild/bin/default.txt
test "$3" = "$TEST_WORKSPACE/default.txt"
test "$(cat "$1")" = default.txt
test "$(cat data.txt)" = data.txt
test ! -e other.txt
test ! -e extra.txt
test "$(cat resources/msg)" = linked
test "$RUNFILES_DIR/alias" -ef resources/msg
"$TEST_SRCDIR/$TEST_WORKSPACE/reader" > "$TEST_TMPDIR/result"
test "$(cat "$TEST_TMPDIR/result")" = answer
read -r relative canonical < paths
test "$(cat "$relative")" = EXTERNAL
test "$(cat "$RUNFILES_DIR/$canonical")" = EXTERNAL
test "$(cat "$(dirname "$relative")/input.txt")" = external
`,
	}
	cache := t.TempDir()
	check := files["check.sh"]
	for _, workspace := range []string{"demo", "_main"} {
		dir := t.TempDir()
		if workspace == "_main" {
			files["MODULE.bazel"] = `module(name = "demo")
bazel_dep(name="assets",version="")
local_path_override(module_name="assets",path="vendor")`
		} else {
			files["WORKSPACE"] += "\n" + `local_repository(name="assets", path="vendor")`
		}
		files["check.sh"] = check + "test \"$TEST_WORKSPACE\" = " + workspace + "\n"
		writeWorkspace(t, dir, files)
		for _, name := range []string{"check.sh", "read.sh"} {
			if err := os.Chmod(filepath.Join(dir, name), 0755); err != nil {
				t.Fatal(err)
			}
		}
		args := bazelArgs(t.TempDir(), true, "--test_strategy=standalone", "--test_output=errors")
		args[slices.Index(args, "build")] = "test"
		if workspace == "_main" {
			args = append(args, moduleFlags()...)
		}
		t.Setenv("FAZEL_ENV_TEST", "first")
		run(t, dir, "bazel", append(args, "//:suite")...)
		for _, value := range []string{"first", "second"} {
			t.Setenv("FAZEL_ENV_TEST", value)
			log := run(t, dir, s.binary, "test", "--cache-dir="+cache, "//:suite")
			if string(log) != "inherited="+value+"\nshard=0\ninherited="+value+"\nshard=1\n" {
				t.Fatalf("expected current shell environment and ordered shards: %s", log)
			}
		}
		// Running an unsharded binary twice must not silently pass.
		cmd := exec.CommandContext(t.Context(), s.binary, "test", "--cache-dir="+cache, "//:unaware")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("TEST_SHARD_STATUS_FILE")) {
			t.Fatalf("expected a missing sharding handshake: %v %s", err, out)
		}
		if err := os.Unsetenv("FAZEL_ENV_TEST"); err != nil {
			t.Fatal(err)
		}
		if got := run(t, dir, s.binary, "run", "--cache-dir="+cache, "//:program"); string(got) != "inherited=fallback\n" {
			t.Fatalf("unset shell variable: %s", got)
		}
		for _, file := range []string{"paths", "collected"} {
			want, err := os.ReadFile(filepath.Join(dir, "bazel-bin", file))
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "fazel-bin", file))
			if err != nil || !bytes.Equal(want, got) {
				t.Fatalf("%s: want %q, got %q (%v)", file, want, got, err)
			}
		}
	}
}

// Many packages imported from one extension share its entire sibling
// mapping. Only the application and one root symlink appear in runfiles.
func BenchmarkRepoMapping(b *testing.B) {
	s := setup(b)
	b.Setenv("USE_BAZEL_VERSION", "7.6.0")
	files := map[string]string{
		"MODULE.bazel": `module(name="demo")
bazel_dep(name="platforms", version="0.0.10")
packages = use_extension("//:packages.bzl", "packages")
use_repo(packages, "group")`,
		"packages.bzl": `def _repo(ctx):
    if ctx.attr.group:
        deps = ["@dep%d//:lib" % i for i in range(512)]
    else:
        deps = []
    ctx.file("BUILD", 'filegroup(name="lib", srcs=%s, visibility=["//visibility:public"])' % deps)
repo = repository_rule(implementation=_repo, attrs={"group":attr.bool()})
def _packages(ctx):
    for i in range(8192):
        repo(name="dep%d" % i)
    repo(name="group", group=True)
packages = module_extension(implementation=_packages)`,
		"BUILD": `load(":app.bzl", "app", "mappings")
[app(name="app%d" % i, dep="@group//:lib") for i in range(4)]
mappings(name="reports", apps=[":app%d" % i for i in range(4)])`,
		"app.bzl": `def _app(ctx):
    exe = ctx.actions.declare_file(ctx.label.name)
    ctx.actions.write(exe, "#!/bin/sh\n", is_executable=True)
    rf = ctx.runfiles(files=[exe], root_symlinks={"_main~packages~dep8191/tool":exe})
    return [DefaultInfo(executable=exe, runfiles=rf)]
app = rule(implementation=_app, executable=True, attrs={"dep":attr.label()})
def _mappings(ctx):
    return [DefaultInfo(files=depset([app[DefaultInfo].files_to_run.repo_mapping_manifest for app in ctx.attr.apps]))]
mappings = rule(implementation=_mappings, attrs={"apps":attr.label_list()})`,
	}
	ref := b.TempDir()
	writeWorkspace(b, ref, files)
	// Use the expanded Bazel 7 format and just the module's imports.
	flags := append(moduleFlags(), "--noenable_workspace", "//:reports")
	run(b, ref, "bazel", bazelArgs(b.TempDir(), true, flags...)...)
	want := readOutputs(b, ref, "bazel")
	if len(want) != 4 || bytes.Count(want["app0.repo_mapping"].data, []byte("\n")) < 512 {
		b.Fatal("expected four Bazel manifests covering the transitive repositories")
	}
	benchmarkAnalysis(b, s, func(tool suite, _ int) int64 {
		dir := b.TempDir()
		writeWorkspace(b, dir, files)
		st := tool.build(b, dir, b.TempDir(), "--repository_disable_download", "//:reports")
		if st.Hit || st.Executed != len(want) {
			b.Fatalf("expected cold mapping actions: %+v", st)
		}
		got := readOutputs(b, dir, "fazel")
		if len(got) != len(want) {
			b.Fatalf("got %d products, want %d", len(got), len(want))
		}
		for name, ref := range want {
			if file := got[name]; file.mode != ref.mode || !bytes.Equal(file.data, ref.data) {
				b.Fatalf("%s differs from Bazel", name)
			}
		}
		return st.Analysis
	})
}

// The manifest returned by FilesToRunProvider is itself an action input.
// A shared graph must rebind absolute paths to the receiving checkout.
func TestRunfilesManifest(t *testing.T) {
	s := setup(t)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + `
bazel_dep(name="support")
bazel_dep(name="libdata")
local_path_override(module_name="support", path="support")
local_path_override(module_name="libdata", path="libdata")
fixtures = use_extension("@support//:extension.bzl", "fixtures")
use_repo(fixtures, marker_alias="marker", other="replaced")
override_repo(fixtures, replaced="libdata")
inject_repo(fixtures, injected="libdata")
tool = use_repo_rule("@support//:extension.bzl", "tool")
tool(name="first")
tool(name="second")
single = use_repo_rule("@support//:extension.bzl", "single")
single(name="third")`,
			"libdata/MODULE.bazel": `module(name="libdata")`,
			"libdata/BUILD":        `filegroup(name="empty", visibility=["//visibility:public"])`,
			"support/MODULE.bazel": `module(name="support")
bazel_dep(name="libdata", repo_name="data_alias")
fixtures = use_extension("//:extension.bzl", "fixtures")
use_repo(fixtures, implicit="payload", alt="replaced")`,
			// These imports appear in the mapping even though no BUILD file
			// loads @implicit or @alt. Only the marker should be fetched
			// from fixtures. Of the direct rules, only @first and @second
			// have the same prefix and should share a wildcard row.
			"support/extension.bzl": `def _repo(ctx):
    if not ctx.name.endswith("marker"):
        fail("unexpected repository fetch: " + ctx.name)
    if ctx.attr.injected != ctx.attr.replaced or ctx.attr.injected.repo_name != "libdata+":
        fail("repository rule labels did not resolve through the root module")
    ctx.file("BUILD", 'filegroup(name="marker", srcs=["@injected//:empty"], visibility=["//visibility:public"])')
repo = repository_rule(implementation=_repo, attrs={"injected":attr.label(), "replaced":attr.label()})
def _fixtures(ctx):
    repo(name="payload")
    repo(name="replaced")
    repo(name="marker", injected="@injected//:empty", replaced="@replaced//:empty")
fixtures = module_extension(implementation=_fixtures)
def _tool(ctx):
    ctx.file("BUILD", 'filegroup(name="tool", visibility=["//visibility:public"])')
tool = repository_rule(implementation=_tool)
single = repository_rule(implementation=_tool)`,
			"support/BUILD": `filegroup(name="marker", visibility=["//visibility:public"])`,
			"BUILD": `load(":tools.bzl", "app", "inspect")
filegroup(name="helper", srcs=["@support//:marker", "@marker_alias//:marker",
    "@first//:tool", "@second//:tool", "@third//:tool"])
app(name="app", data="name with spaces", helper=":helper")
alias(name="service", actual=":app")
inspect(name="report", binary=":service")`,
			"name with spaces": "value\n",
			"tools.bzl": `def _app(ctx):
    exe = ctx.actions.declare_file(ctx.label.name)
    ctx.actions.write(exe, "#!/bin/sh\nexit 0\n", is_executable=True)
    rf = ctx.runfiles(files=[ctx.file.data], symlinks={"alias":ctx.file.data},
        root_symlinks={"libdata+/root":exe, "support++fixtures+payload/other":exe})
    return [DefaultInfo(executable=exe, runfiles=rf)]
app = rule(implementation=_app, executable=True, attrs={"data":attr.label(allow_single_file=True), "helper":attr.label()})

def _inspect(ctx):
    info = ctx.attr.binary[DefaultInfo].files_to_run
    m = info.runfiles_manifest
    out = ctx.actions.declare_file("report.txt")
    mapping = info.repo_mapping_manifest
    ctx.actions.run_shell(inputs=[m, mapping], outputs=[out], use_default_shell_env=True,
        arguments=[m.short_path, m.owner.name, m.path, mapping.path, out.path],
        command='echo "$1 $2" > "$5"; cat "$3" "$4" >> "$5"')
    return [DefaultInfo(files=depset([out]))]
inspect = rule(implementation=_inspect, attrs={"binary":attr.label()})`,
		})
		return dir
	}
	read := func(dir, tool string) string {
		t.Helper()
		bin, err := filepath.EvalSymlinks(filepath.Join(dir, tool+"-bin"))
		if err != nil {
			t.Fatal(err)
		}
		target, err := os.Readlink(filepath.Join(bin, "app.runfiles/MANIFEST"))
		if err != nil || target != filepath.Join(bin, "app.runfiles_manifest") {
			t.Fatalf("unexpected MANIFEST link: %q, %v", target, err)
		}
		data, err := os.ReadFile(filepath.Join(bin, "report.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer(bin+"/", "output/", dir+"/", "source/").Replace(string(data))
	}
	ref := checkout()
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:report")...)
	want := read(ref, "bazel")
	seed := t.TempDir()
	remote := httptest.NewServer(cache.Store{Dir: seed}.Handler())
	defer remote.Close()
	for i, strategy := range []string{"local", "local", "isolated"} {
		dir := checkout()
		local := seed
		if i == 1 {
			local = t.TempDir()
		}
		for _, warm := range []bool{false, true} {
			st := s.build(t, dir, local, "--remote-cache="+remote.URL, "--spawn_strategy="+strategy, "//:report")
			if warm && (!st.Hit || st.Executed != 0) || i == 1 && (!st.Hit || st.Evaluations != 0) {
				t.Fatalf("checkout %d, warm=%v: %+v", i, warm, st)
			}
			if got := read(dir, "fazel"); got != want {
				t.Fatalf("strategy %s, warm=%v\nBazel: %s\nFazel: %s", strategy, warm, want, got)
			}
		}
	}
	for _, tc := range []struct{ change, want string }{
		{`inject_repo(fixtures, injected="libdata", payload="libdata")`, "use override_repo"},
		{`inject_repo(fixtures, injected="unknown")`, "unknown repository @unknown"},
		{`inject_repo(fixtures, replaced="libdata")`, "duplicate inject_repo"},
		{"inject_repo(fixtures, \"libdata\")\nuse_repo(fixtures, other=\"libdata\")", "cannot import injected repository"},
	} {
		dir := checkout()
		editArchiveSource(t, filepath.Join(dir, "MODULE.bazel"), `inject_repo(fixtures, injected="libdata")`, tc.change)
		cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+seed, "//:report")
		cmd.Dir = dir
		if log, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(log, []byte(tc.want)) {
			t.Fatalf("%s: want %q, got %v: %s", tc.change, tc.want, err, log)
		}
	}
}

// rules_shell 0.10.0 installs the Bash wrapper and the POSIX implementation
// at fixed runfiles paths. The same launcher is also used as a genrule tool.
func TestBashRunfiles(t *testing.T) {
	s := setup(t)
	module, err := os.ReadFile(filepath.Join(os.Getenv(vitestSDKProject.src), "MODULE.base"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := func() string {
		dir := vitestSDKProject.checkout(t)
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": string(module) + "\n" + `bazel_dep(name = "rules_shell", version = "0.10.0")`,
			"BUILD": `load("@rules_shell//shell:sh_binary.bzl", "sh_binary")
exports_files(["bash.patch"])
sh_binary(name = "format", srcs = ["format.sh"], deps = ["@bazel_tools//tools/bash/runfiles"], data = ["message"])
genrule(name = "use_format", tools = [":format"], outs = ["result"], cmd = "$(location :format) > $@")`,
			"message": "found\n",
			"format.sh": "#!" + os.Getenv("BAZEL_SH") + `
set -eu
export RUNFILES_DIR="${RUNFILES_DIR:-$0.runfiles}"
source "$RUNFILES_DIR/bazel_tools/tools/bash/runfiles/runfiles.bash"
cat "$(rlocation _main/message)"
`,
		})
		if err := os.Chmod(filepath.Join(dir, "format.sh"), 0755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	ref := checkout()
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(t.TempDir(), "build", "//:use_format", "//:format")...)
	want, err := os.ReadFile(filepath.Join(ref, "bazel-bin/result"))
	if err != nil || string(want) != "found\n" {
		t.Fatalf("Bazel runfiles: %q: %v", want, err)
	}
	cache := t.TempDir()
	for _, version := range []string{"", "9.3.3"} {
		t.Setenv("USE_BAZEL_VERSION", version)
		dir := checkout()
		s.build(t, dir, cache, "//:use_format", "//:format")
		if got, err := os.ReadFile(filepath.Join(dir, "fazel-bin/result")); err != nil || !bytes.Equal(want, got) {
			t.Fatalf("genrule: %q: %v", got, err)
		}
		for range 2 {
			dir := checkout()
			if got := run(t, dir, s.binary, "run", "--repository_disable_download", "--cache-dir="+cache, "//:format"); !bytes.Equal(want, got) {
				t.Fatalf("launcher: %q", got)
			}
		}
	}
}

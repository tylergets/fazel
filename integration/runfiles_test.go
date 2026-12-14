package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func (s suite) checkRulePrograms(t *testing.T, dir, ref, cacheDir string) {
	t.Helper()
	launch := func(target string) []byte {
		t.Helper()
		return run(t, dir, s.binary, "run", "--cache-dir", cacheDir, target)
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
    return DefaultInfo(
        files=depset([default]),
        data_runfiles=ctx.runfiles().merge(ctx.runfiles(files=[data])),
        default_runfiles=ctx.runfiles(files=[other]),
    )
split = rule(implementation=_split)`,
		"BUILD": `load(":defs.bzl", "split")
split(name="dep")
genrule(name="text", outs=["out.txt"], cmd="echo answer > $@")
sh_library(name="lib", srcs=["lib.sh"], data=[":text"])
sh_binary(name="reader", srcs=["read.sh"], deps=[":lib"])
genrule(name="locations", srcs=["@assets//texts:message"], outs=["paths"],
    cmd="echo $(rootpath @assets//texts:message) $(rlocationpath @assets//texts:message) > $@")
sh_test(name="read_test", srcs=["check.sh"], data=[":dep", ":reader", ":locations", "@assets//texts:message", "@assets//texts:input.txt"],
    args=["$(location :dep)", "$(execpath :dep)", "$(rlocationpath :dep)"])
test_suite(name="suite", tests=[":read_test"])`,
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
		run(t, dir, "bazel", append(args, "//:suite")...)
		run(t, dir, s.binary, "test", "--cache-dir="+cache, "//:suite")
		want, err := os.ReadFile(filepath.Join(dir, "bazel-bin", "paths"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "fazel-bin", "paths"))
		if err != nil || !bytes.Equal(want, got) {
			t.Fatalf("runfile paths: want %q, got %q (%v)", want, got, err)
		}
	}
}

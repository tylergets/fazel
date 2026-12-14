package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestRunfiles(t *testing.T) {
	s := setup(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"WORKSPACE": `workspace(name = "demo")`,
		"BUILD": `genrule(name="text", outs=["out.txt"], cmd="echo answer > $@")
sh_library(name="lib", srcs=["lib.sh"], data=[":text"])
sh_binary(name="reader", srcs=["read.sh"], deps=[":lib"])
genrule(name="locations", srcs=["@assets//texts:message"], outs=["paths"],
    cmd="echo $(rootpath @assets//texts:message) $(rlocationpath @assets//texts:message) > $@")
sh_test(name="read_test", srcs=["check.sh"], data=[":reader", ":locations", "@assets//texts:message", "@assets//texts:input.txt"])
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

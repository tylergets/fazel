package integration_test

import (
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
sh_test(name="read_test", srcs=["check.sh"], data=[":reader"])
test_suite(name="suite", tests=[":read_test"])`,
		"lib.sh":  "read_text() { cat out.txt; }\n",
		"read.sh": "#!" + bash + "\nset -eu\nsource lib.sh\nread_text\n",
		"check.sh": "#!" + bash + `
set -eu
test "$TEST_SRCDIR/$TEST_WORKSPACE" -ef .
"$TEST_SRCDIR/$TEST_WORKSPACE/reader" > "$TEST_TMPDIR/result"
test "$(cat "$TEST_TMPDIR/result")" = answer
`,
	}
	cache := t.TempDir()
	check := files["check.sh"]
	for _, workspace := range []string{"demo", "_main"} {
		dir := t.TempDir()
		if workspace == "_main" {
			files["MODULE.bazel"] = `module(name = "demo")`
		}
		files["check.sh"] = check + "test \"$TEST_WORKSPACE\" = " + workspace + "\n"
		writeWorkspace(t, dir, files)
		for _, name := range []string{"check.sh", "read.sh"} {
			if err := os.Chmod(filepath.Join(dir, name), 0755); err != nil {
				t.Fatal(err)
			}
		}
		if workspace == "demo" {
			args := bazelArgs(t.TempDir(), true, "--test_strategy=standalone", "--test_output=errors", "//:suite")
			args[slices.Index(args, "build")] = "test"
			run(t, dir, "bazel", args...)
		}
		run(t, dir, s.binary, "test", "--cache-dir="+cache, "//:suite")
	}
}

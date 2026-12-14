package integration_test

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"fazel/internal/cache"
)

// After a conditional include changes, the new transitive header must
// invalidate the correct object even in a fresh checkout with only HTTP reuse.
func TestHeaderEdits(t *testing.T) {
	s := setup(t)
	remote := httptest.NewServer(cache.Store{Dir: t.TempDir()}.Handler())
	defer remote.Close()
	files := map[string]string{
		"WORKSPACE": "",
		"BUILD": `cc_library(name="api", hdrs=["include/dispatch.h","include/left.h","include/right.h"],
            strip_include_prefix="include", include_prefix="api")
cc_binary(name="app", srcs=["main.c","value.c"], deps=[":api"])`,
		"main.c":             "#include <stdio.h>\nint value(void);\nint main(void) { printf(\"%d\\n\", value()); }\n",
		"value.c":            "#include <api/dispatch.h>\nint value(void) { return VALUE; }\n",
		"include/dispatch.h": "#include \"left.h\"\n",
		"include/left.h":     "#define VALUE 1\n",
		"include/right.h":    "#define VALUE 2\n",
	}
	var bin string
	for _, edit := range []struct {
		path, content, output string
		executed              int
	}{
		{"", "", "1\n", 3},
		{"left.h", "#define VALUE 3\n", "3\n", 2},
		{"dispatch.h", "#include \"right.h\"\n", "2\n", 2},
		{"left.h", "#define VALUE 4\n", "2\n", 0},
		{"right.h", "#define VALUE 5\n", "5\n", 2},
	} {
		if edit.path != "" {
			files["include/"+edit.path] = edit.content
		}
		dir := t.TempDir()
		writeWorkspace(t, dir, files)
		st := s.build(t, dir, t.TempDir(), "--remote-cache="+remote.URL, "--remote-upload", "//:app")
		bin = filepath.Join(dir, "fazel-bin", "app")
		if got := string(run(t, dir, bin)); got != edit.output || st.Executed != edit.executed || st.Restored != 3-edit.executed {
			t.Fatalf("after %s: output %q, %+v", edit.path, got, st)
		}
	}
	ref := t.TempDir()
	writeWorkspace(t, ref, files)
	want, err := os.ReadFile(filepath.Join(s.bazel(t, ref, "--dynamic_mode=off", "//:app"), "app"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(bin)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("incremental binary differs from clean Bazel build: %v", err)
	}
}

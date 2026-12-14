package integration_test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A provider carries a generated file across packages. The default output
// is inspected during analysis but must not be built as a side effect.
func TestProviderOutputs(t *testing.T) {
	s := setup(t)
	files := map[string]string{
		"WORKSPACE": "",
		"lib/BUILD": `load(":rules.bzl", "library")
library(name="data", public="unused", private="used", visibility=["//visibility:public"])`,
		"lib/rules.bzl": `Files = provider(fields=["inputs"])
def _library(ctx):
    ctx.actions.write(ctx.outputs.public, "unused")
    ctx.actions.write(ctx.outputs.private, "private\n")
    return [DefaultInfo(files=depset([ctx.outputs.public])), Files(inputs=depset([ctx.outputs.private]))]
library = rule(implementation=_library, attrs={"public": attr.output(), "private": attr.output()})

def _consume(ctx):
    dep = ctx.attr.dep
    args = ctx.actions.args().add(ctx.outputs.out).add(dep.label.name)
    args.add(dep[DefaultInfo].files.to_list()[0].basename)
    args.add_all(dep[Files].inputs)
    ctx.actions.run_shell(inputs=dep[Files].inputs, outputs=[ctx.outputs.out], arguments=[args],
        use_default_shell_env=True, command='echo "$2 $3" > "$1"; cat "$4" >> "$1"')
consume = rule(implementation=_consume, attrs={"dep": attr.label(providers=[Files]), "out": attr.output()})`,
		"BUILD": `load("//lib:rules.bzl", "consume")
consume(name="result", dep="//lib:data", out="out")
filegroup(name="empty")
consume(name="invalid", dep=":empty", out="bad")`,
	}
	dir, ref, cache := t.TempDir(), t.TempDir(), t.TempDir()
	writeWorkspace(t, ref, files)
	writeWorkspace(t, dir, files)
	p := project{name: "provider inputs", count: 2}
	want := p.products(t, s.bazel(t, ref, "//:result"))
	s.build(t, dir, cache, "//:result")
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	cmd := exec.CommandContext(t.Context(), s.binary, "build", "--cache-dir="+cache, "//:invalid")
	cmd.Dir = dir
	if log, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(log), "lacks required provider") {
		t.Fatalf("expected missing provider rejection: %v %s", err, log)
	}
}

// Each layer consumes the previous layer through overlapping diamonds.
// The terminal genrule reads the upstream rule's DefaultInfo in order.
func BenchmarkProviders(b *testing.B) {
	const layers, width = 128, 16
	dir := generatorProject.checkout(b)
	files := map[string]string{}
	for i := range layers {
		pkg := fmt.Sprintf("layer%03d", i)
		var build strings.Builder
		build.WriteString(`load("//depsets:foo.bzl", "foo_library")
package(default_visibility = ["//visibility:public"])
`)
		for j := range width {
			deps := ""
			if i > 0 {
				deps = fmt.Sprintf(`"//layer%03d:n%d", "//layer%03d:n%d"`, i-1, j, i-1, (j+1)%width)
			}
			fmt.Fprintf(&build, "foo_library(name=\"n%d\",srcs=[\"%d.foo\"],deps=[%s])\n", j, j, deps)
			files[fmt.Sprintf("%s/%d.foo", pkg, j)] = fmt.Sprintf("%d:%d\n", i, j)
		}
		if i == layers-1 {
			fmt.Fprintf(&build, `foo_library(name="all_files", srcs=[], deps=[":n%%d" %% i for i in range(%d)])
genrule(name="bundle", srcs=[":all_files"], outs=["bundle.txt"], cmd="cat $(SRCS) > $@")`, width)
		}
		files[pkg+"/BUILD"] = build.String()
	}
	writeWorkspace(b, dir, files)
	b.Setenv("MODULE_LAYERS_SRC", dir)
	layersProject := project{"2,048 layered libraries", "MODULE_LAYERS_SRC", []string{fmt.Sprintf("//layer%03d:bundle", layers-1)}, 1}
	benchmarkProjects(b, []project{providersProject, layersProject}, `- The unmodified rules workspace at bazelbuild/examples b3cd192 uses
  rules_python 0.25.0 from the offline registry. Its Python compiler reads
  seven source files through a diamond. We compare the exec launcher, its
  concatenated output and the two sums from the provider examples. Bazel
  handles the launcher and sums internally. Fazel restores all four actions.
- The synthetic graph adds 128 packages of 16 libraries to a separate copy
  of that workspace. Each library uses the original depsets/foo.bzl rule.
  Each layer after the first depends on overlapping pairs in the previous
  layer. A genrule concatenates all 2,048 sources in depset order.
`)
}

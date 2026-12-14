package integration_test

import (
	"fmt"
	"strings"
	"testing"
)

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

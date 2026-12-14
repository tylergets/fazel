package integration_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkStarlark(b *testing.B) {
	benchmarkProjects(b, []project{starlarkProject}, `- Build the interpreter and four test targets from Bazel 7.6.0. Nix copies
  the original Java packages and BUILD files, provides a root module and
  binds 17 JARs from Bazel's maven_install.json using java_import.
  Both tools use full imported JARs (Bazel --nouse_ijars), Turbine for
  source dependencies, JavaBuilder 13.8 and the pinned OpenJDK 21.
- The 71 files include 13 exec products, all five generated source JARs,
  four test launchers and both platform JARs. The upstream packages
  compile 124 distinct Java sources. Test execution is outside the timer.
- Each edit changes a diagnostic in StarlarkMethodProcessor in a fresh
  checkout with warm disk caches. Its compiler and four consumers must
  rerun, with 18 other Fazel actions restored. Check all outputs against
  the edited Bazel build, including the processor implementation JAR.
`)
}

func editJavaProcessor(b *testing.B, dir string) {
	file := filepath.Join(dir, "src/main/java/net/starlark/java/annot/processor/StarlarkMethodProcessor.java")
	data, err := os.ReadFile(file)
	if err != nil {
		b.Fatal(err)
	}
	edited := bytes.Replace(data, []byte(`"unreachable"`), []byte(`"expected a mirrored type"`), 1)
	if bytes.Equal(data, edited) {
		b.Fatal("processor diagnostic not found")
	}
	if err := os.WriteFile(file, edited, 0644); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkJavaFootprint(b *testing.B) {
	benchmarkBuild(b, javaProject, func(dir string) {
		if err := os.CopyFS(dir, os.DirFS(os.Getenv(javaProject.src))); err != nil {
			b.Fatal(err)
		}
	})
}

var javaToolProject = project{"Java generator", javaProject.src, []string{"//:second"}, 9}

// Force a new consumer to execute with a restored launcher and JAR.
func TestJavaTool(t *testing.T) {
	s := setup(t)
	p := javaToolProject
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `bazel_dep(name = "rules_java", version = "7.11.1")`,
			"BUILD": `load("@rules_java//java:defs.bzl", "java_binary")
java_binary(name = "Generate", srcs = ["java/example/Generate.java"])
[genrule(name = n, tools = [":Generate"], outs = [n + ".txt"],
    cmd = "$(location :Generate) $@ > $@") for n in ["first", "second"]]`,
			"java/example/Generate.java": `package example;
public class Generate {
    public static void main(String[] args) { System.out.println(args[0]); }
}`,
		})
		return dir
	}
	ref := checkout()
	s.bazel(t, ref, p.bazelTargets()...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	dir, cache := checkout(), t.TempDir()
	s.build(t, checkout(), cache, "//:first")
	if st := s.build(t, dir, cache, p.targets...); st.Restored != 4 || st.Executed != 1 {
		t.Fatalf("expected only the second consumer to execute: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
}

// A generated implementation can change without changing its interface.
// Compare both versions with Bazel, including Turbine header JARs, jdeps
// and the classpath in the launch script. Always run from a fresh tree.
func TestJavaLibraries(t *testing.T) {
	s := setup(t)
	const runner = "//app:runner"
	p := project{"Java libraries", javaProject.src, []string{runner}, 21}
	files := map[string]string{
		"MODULE.bazel": `bazel_dep(name = "rules_java", version = "7.11.1")`,
		"BUILD": `load("@rules_java//java:defs.bzl", "java_library")
genrule(name = "generate", srcs = ["Message.in"], outs = ["Message.java"], cmd = "cp $< $@")
java_library(name = "message", srcs = [":generate"])
java_library(name = "greeter", srcs = ["Greeting.java"], deps = [":message"],
    visibility = ["//visibility:public"])`,
		"Greeting.java": `package example;
public class Greeting {
    public static void sayHi() { System.out.println(Message.text()); }
}`,
		"app/BUILD": `load("@rules_java//java:defs.bzl", "java_binary")
java_binary(name = "runner", srcs = ["Runner.java"], main_class = "example.app.Runner",
    deps = ["//:greeter"])`,
		"app/Runner.java": `package example.app;
public class Runner {
    public static void main(String[] args) { example.Greeting.sayHi(); }
}`,
	}
	cache := t.TempDir()
	for i, message := range []string{"Hello", "World"} {
		files["Message.in"] = fmt.Sprintf(`package example;
public class Message {
    public static String text() { return "%s"; }
}`, message)
		ref, dir := t.TempDir(), t.TempDir()
		writeWorkspace(t, ref, files)
		writeWorkspace(t, dir, files)
		s.bazel(t, ref, p.bazelTargets()...)
		st := s.build(t, dir, cache, runner)
		if st.Hit != (i == 1) || st.Executed+st.Restored != 9 || st.Restored != i*6 {
			t.Fatalf("expected only the generator, leaf compiler and leaf header to rerun after edit: %+v", st)
		}
		compareProducts(t, p.products(t, filepath.Join(ref, "bazel-bin")), p.products(t, filepath.Join(dir, "fazel-bin")))
		if got := run(t, dir, s.binary, "run", "--cache-dir", cache, runner); string(got) != message+"\n" {
			t.Fatalf("expected %q, got %q", message, got)
		}
	}
}

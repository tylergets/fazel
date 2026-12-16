package integration_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func BenchmarkStarlark(b *testing.B) {
	benchmarkProjects(b, []project{starlarkProject}, `- Build the interpreter and four test targets from Bazel 7.6.0. Nix copies
  the original Java packages and BUILD files, provides a root module and
  binds the required JARs from Bazel's maven_install.json using java_import.
  Both tools use Bazel's default interface JARs, Turbine for source
  dependencies, JavaBuilder 13.8 and the pinned OpenJDK 21.
- The 124 products include 29 native objects, the upstream ijar executable,
  17 target and six exec interface JARs, five generated source JARs, four
  test launchers and both platform JARs. The upstream packages compile 124
  distinct Java sources. Test execution is outside the timer.
- Each edit starts from the original sources in a fresh checkout with warm
  disk caches. Changing a JUnit status message reruns one ijar action but
  leaves its interface and all 124 outputs unchanged (75 Fazel cache hits).
  Changing a diagnostic in StarlarkMethodProcessor reruns its compiler and
  four consumers (71 hits). Both tools run processors from full JARs.
`)
}

const processorPackage = "src/test/java/net/starlark/java/annot/processor"
const processorJar = processorPackage + "/StarlarkMethodProcessorTest.jar"

var javaResources = project{"StarlarkMethodProcessorTest", starlarkProject.src, []string{
	"//" + processorPackage + ":StarlarkMethodProcessorTest",
}, 115}

func editJavaResource(t testing.TB, dir string) {
	t.Helper()
	editArchiveSource(t, filepath.Join(dir, processorPackage, "testsources/GoldenCase.java"),
		"various proper uses", "valid uses")
}

// The test compiles Java sources loaded from its own JAR, including cases
// which must fail with specific annotation processor diagnostics.
func TestJavaResources(t *testing.T) {
	s := setup(t)
	p := javaResources
	ref, root := p.checkout(t), t.TempDir()
	args := bazelArgs(root, true, p.bazelTargets()...)
	args[slices.Index(args, "build")] = "test"
	run(t, ref, "bazel", append(args, "--test_strategy=standalone", "--test_output=errors")...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	dir, local, _ := s.checkProjectCaches(t, p, want)
	got := run(t, dir, s.binary, append([]string{"test", "--cache-dir=" + local}, p.targets...)...)
	if !bytes.Contains(got, []byte("OK (30 tests)")) {
		t.Fatalf("annotation processor tests: %s", got)
	}
	editJavaResource(t, ref)
	editJavaResource(t, dir)
	run(t, ref, "bazel", bazelArgs(root, true, p.bazelTargets()...)...)
	edited := p.products(t, filepath.Join(ref, "bazel-bin"))
	if want[processorJar] == edited[processorJar] {
		t.Fatal("editing a bundled Java source did not change the test JAR")
	}
	st := s.build(t, dir, local, p.targets...)
	if !st.Hit || st.Executed != 1 || st.Restored != p.actions()-1 {
		t.Fatalf("expected only singlejar to rerun: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
	t.Logf("30 JUnit tests passed; %d products matched after resource edit: %+v", len(edited), st)
}

func BenchmarkJavaResources(b *testing.B) {
	benchmarkProjects(b, []project{javaResources}, `- Reproduce with `+"`./scripts/benchmark.sh --java-resources 3`"+`.
  Both tools build the original StarlarkMethodProcessorTest target from
  Bazel 7.6.0 with rules_java 7.11.1, Java Tools 13.8 and OpenJDK 21.
- Eight jobs, alternating tool order, Bazel batch mode. Cold builds start
  with empty action caches. The edit reuses the original checkout. Fresh
  workers use empty local caches and independently seeded loopback HTTP caches.
- The 115 products include the exec-configured ijar and singlejar tools,
  their C++ objects, the compiled class JAR and the test JAR containing
  31 Java source resources. Test execution is outside the timer.
- A comment edit in GoldenCase.java changes only the resource JAR.
  Fazel runs singlejar and restores the other 79 actions.
`)
}

// Change a string literal in a JUnit method without changing the class API.
// Keep the UTF-8 constant the same length so the class stays valid.
func editJUnit(t testing.TB, dir string) {
	t.Helper()
	run(t, dir, "python3", "-c", `
from zipfile import ZipFile
jar = "third_party/junit.jar"
with ZipFile(jar) as src:
    files = [(entry, src.read(entry)) for entry in src.infolist()]
with ZipFile(jar, "w") as dst:
    for entry, data in files:
        if entry.filename == "org/junit/internal/TextListener.class":
            assert data.count(b"Time: ") == 1
            data = data.replace(b"Time: ", b"Took: ")
        dst.writestr(entry, data)
`)
}

func editJavaProcessor(b testing.TB, dir string) {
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

var javaToolProject = project{"Java generator", javaProject.src, []string{"//:second"}, 47}

// Force a new consumer to execute with a restored launcher and JAR.
func TestJavaTool(t *testing.T) {
	s := setup(t)
	p := javaToolProject
	checkout := func() string {
		dir := t.TempDir()
		writeWorkspace(t, dir, map[string]string{
			"MODULE.bazel": `bazel_dep(name = "rules_java", version = "7.11.1")`,
			"BUILD": `load("@rules_java//java:defs.bzl", "java_binary", "java_library")
genrule(name = "template", outs = ["templates/example/prefix.txt"], cmd = "printf 'generated:' > $@")
java_library(name = "assets", resources = [":template"], resource_strip_prefix = "templates")
java_library(name = "invalid", resources = [":template"], resource_strip_prefix = "temp")
java_binary(name = "Generate", srcs = ["java/example/Generate.java"],
    resources = ["src/main/resources/example/suffix.txt", "java/example/format.txt"] + glob(["assets/*.txt"]),
    runtime_deps = [":assets"])
[genrule(name = n, tools = [":Generate"], outs = [n + ".txt"],
    cmd = "$(location :Generate) $@ > $@") for n in ["first", "second"]]`,
			"java/example/format.txt":               "%s%s%s",
			"src/main/resources/example/suffix.txt": "!\n",
			"java/example/Generate.java": `package example;
public class Generate {
    private static String read(String name) throws Exception {
        try (var input = Generate.class.getResourceAsStream(name)) {
            return new String(input.readAllBytes(), java.nio.charset.StandardCharsets.UTF_8);
        }
    }
    public static void main(String[] args) throws Exception {
        System.out.printf(read("format.txt"), read("prefix.txt"), args[0], read("suffix.txt"));
    }
}`,
		})
		// Force SingleJar to read a shell-quoted response file.
		writeWorkspace(t, dir, javaBulkFiles("assets", ".txt", "data"))
		return dir
	}
	ref := checkout()
	s.bazel(t, ref, p.bazelTargets()...)
	want := p.products(t, filepath.Join(ref, "bazel-bin"))
	dir, cache := checkout(), t.TempDir()
	s.build(t, checkout(), cache, "//:first")
	if st := s.build(t, dir, cache, p.targets...); st.Restored != 40 || st.Executed != 1 {
		t.Fatalf("expected only the second consumer to execute: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	cmd := exec.Command(s.binary, "build", "--cache-dir="+cache, "//:invalid")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("Resource file 'templates/example/prefix.txt' is not under the specified prefix")) {
		t.Fatalf("invalid resource_strip_prefix: %v: %s", err, out)
	}
}

// Exceed the 32 KiB command line limit with paths containing spaces.
func javaBulkFiles(dir, extension, content string) map[string]string {
	files := make(map[string]string)
	for i := range 192 {
		files[fmt.Sprintf("%s/%s %03d%s", dir, strings.Repeat("long", 44), i, extension)] = content
	}
	return files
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
java_library(name = "message", srcs = [":generate"] + glob(["src/*.java"]))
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
	// JavaBuilder and Turbine both need unquoted response files.
	for name, data := range javaBulkFiles("src", ".java", "package example;") {
		files[name] = data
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

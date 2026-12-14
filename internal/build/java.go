package build

import (
	"fmt"
	"os"
	"path"
	"strings"
)

const (
	javaRuntime = "rules_java~~toolchains~local_jdk"
	javaBin     = "external/" + javaRuntime + "/bin/java"
	javaStub    = "external/bazel_tools/tools/jdk/java_stub_template.txt"
)

type javaToolchain struct {
	home, tools, boot string
	jvm, javac        stringList
}

// Match the Nix Bazel toolchain: local JDK 21 targeting Java 17. Load the
// compiler options from the selected rules_java module, once per configuration.
func (a *analyzer) javaToolchain() (*javaToolchain, error) {
	if a.java != nil {
		return a.java, nil
	}
	r, err := a.resolver()
	if err != nil {
		return nil, err
	}
	const repo = "rules_java~"
	if r.versions[repo] != "7.11.1" || a.cpu() != "k8" {
		return nil, fmt.Errorf("Java requires rules_java 7.11.1 and the k8 toolchain")
	}
	if _, err := r.resolve(repo, "rules_java"); err != nil {
		return nil, err
	}
	tc := &javaToolchain{home: os.Getenv("FAZEL_JAVA_HOME"), tools: os.Getenv("FAZEL_JAVA_TOOLS")}
	if !path.IsAbs(tc.home) || !path.IsAbs(tc.tools) {
		return nil, fmt.Errorf("set FAZEL_JAVA_HOME and FAZEL_JAVA_TOOLS to the pinned JDK and Java tools directories")
	}
	for _, key := range []string{"FAZEL_JAVA_HOME", "FAZEL_JAVA_TOOLS"} {
		a.graph.RepoEnv[key] = environmentKey(key)
	}
	// Resolve the local runtime and compiler tools without instantiating
	// the extension's remote JDK repositories for every host platform.
	const tools = "rules_java~~toolchains~remote_java_tools"
	r.imports[repo]["remote_java_tools"] = repoImport{name: tools}
	a.graph.Repositories[tools] = &repository{Root: tc.tools}
	a.graph.Repositories[javaRuntime] = &repository{Root: tc.home}
	const pkg = "external/" + repo + "/toolchains"
	defs, err := a.newLoader(pkg).load(pkg, ":default_java_toolchain.bzl")
	if err != nil {
		return nil, err
	}
	if err := tc.jvm.Unpack(defs["BASE_JDK9_JVM_OPTS"]); err != nil {
		return nil, err
	}
	if err := tc.javac.Unpack(defs["DEFAULT_JAVACOPTS"]); err != nil {
		return nil, err
	}
	// The bootclasspath is a real upstream generator. Its two class files
	// and JAR are independently reusable across packages and worktrees.
	const src = pkg + "/DumpPlatformClassPath.java"
	base := a.binPrefix() + pkg + "/platformclasspath"
	dir := base + "_classes"
	classes := []string{dir + "/DumpPlatformClassPath.class", dir + "/DumpPlatformClassPath$1.class"}
	tc.boot = base + ".jar"
	a.graph.Sources = append(a.graph.Sources, src, javaStub, javaBin)
	a.graph.Actions = append(a.graph.Actions,
		action{Inputs: []string{src}, Outputs: classes, Args: []string{
			tc.home + "/bin/javac", "-source", "8", "-target", "8", "-Xlint:-options", "-J-XX:-UsePerfData", "-d", dir, src,
		}},
		action{Inputs: classes, Outputs: []string{tc.boot}, Args: []string{
			tc.home + "/bin/java", "-XX:+IgnoreUnrecognizedVMOptions", "-XX:-UsePerfData",
			"--add-exports=jdk.compiler/com.sun.tools.javac.api=ALL-UNNAMED",
			"--add-exports=jdk.compiler/com.sun.tools.javac.platform=ALL-UNNAMED",
			"--add-exports=jdk.compiler/com.sun.tools.javac.util=ALL-UNNAMED",
			"-cp", dir, "DumpPlatformClassPath", tc.boot, tc.home,
		}},
	)
	a.java = tc
	return tc, nil
}

func javaMain(l label, srcs []string) (string, error) {
	name := path.Join(l.pkg, l.name)
	for _, src := range srcs {
		if path.Base(src) == l.name+".java" {
			name = strings.TrimSuffix(src, ".java")
			break
		}
	}
	parts := strings.Split(name, "/")
	for i, part := range parts[:len(parts)-1] {
		switch part {
		case "java", "javatests", "src", "testsrc":
			if part == "src" && i+3 < len(parts) && (parts[i+1] == "main" || parts[i+1] == "test") && parts[i+2] == "java" {
				i += 2
			}
			return strings.Join(parts[i+1:], "."), nil
		}
	}
	return "", fmt.Errorf("main_class was not provided and cannot be inferred from %s", name)
}

func (a *analyzer) compileJava(l label, r *rule, srcs, runtime []string) (target, error) {
	if len(srcs) == 0 {
		return target{}, fmt.Errorf("%s requires Java sources", r.kind)
	}
	for _, src := range srcs {
		if !strings.HasSuffix(src, ".java") {
			return target{}, fmt.Errorf("expected a .java source, got %s", src)
		}
	}
	tc, err := a.javaToolchain()
	if err != nil {
		return target{}, err
	}
	base := a.binPrefix() + path.Join(l.pkg, l.name)
	jar := base + ".jar"
	outputs := []string{jar, base + "-native-header.jar", jar + "_manifest_proto", base + ".jdeps"}
	args := append([]string{tc.home + "/bin/java"}, tc.jvm...)
	args = append(args, "-jar", tc.tools+"/JavaBuilder_deploy.jar",
		"--output", jar, "--native_header_output", outputs[1], "--output_manifest_proto", outputs[2],
		"--compress_jar", "--output_deps_proto", outputs[3], "--bootclasspath", tc.boot, "--system", tc.home, "--sources")
	args = append(args, srcs...)
	args = append(args, "--javacopts", "-source", "17", "-target", "17")
	args = append(args, tc.javac...)
	args = append(args, "--", "--target_label", l.String(), "--strict_java_deps", "ERROR",
		"--experimental_fix_deps_tool", "add_dep", "--reduce_classpath_mode", "JAVABUILDER_REDUCED")
	a.graph.Actions = append(a.graph.Actions, action{Inputs: append([]string{tc.boot}, srcs...), Outputs: outputs, Args: args})

	main := r.main
	if main == "" {
		main, err = javaMain(l, srcs)
		if err != nil {
			return target{}, err
		}
	}
	ws, err := a.graph.workspace()
	if err != nil {
		return target{}, err
	}
	if !simpleName.MatchString(main) {
		return target{}, fmt.Errorf("unsupported main_class %q", main)
	}
	a.graph.Actions = append(a.graph.Actions, action{
		Inputs: []string{javaStub}, Outputs: []string{base},
		Text: &textAction{Substitutions: [][2]string{
			{"%runfiles_manifest_only%", ""}, {"%workspace_prefix%", ws + "/"},
			{"%javabin%", "JAVABIN=${JAVABIN:-${JAVA_RUNFILES}/" + javaRuntime + "/bin/java}"},
			{"%needs_runfiles%", "1"}, {"%set_jacoco_metadata%", ""}, {"%set_jacoco_main_class%", ""},
			{"%set_jacoco_java_runfiles_root%", ""}, {"%java_start_class%", main}, {"%jvm_flags%", ""},
			{"%classpath%", `"${RUNPATH}` + shortPath(strings.TrimPrefix(jar, a.binPrefix())) + `"`},
		}},
	})
	return target{files: []string{base, jar}, programs: []string{base}, runfiles: append(runtime, jar, javaBin)}, nil
}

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
	// One-shot compiler processes finish before the optimizing JIT pays off.
	javaStartup = "-XX:TieredStopAtLevel=1"
)

type javaToolchain struct {
	home, tools, boot string
	jvm, javac        stringList
}

type javaAttrs struct {
	deps, runtime, opts stringList
}

type javaInfo struct {
	jar, hjar, jdeps string
	deps, runtime    []*javaInfo
	data             []string
	header           *action
}

func (a *analyzer) javaDeps(pkg string, labels []string) ([]*javaInfo, error) {
	var deps []*javaInfo
	for _, text := range labels {
		l, err := a.parseLabel(pkg, text)
		if err != nil {
			return nil, err
		}
		dep, err := a.resolve(l, pkg)
		if err != nil {
			return nil, err
		}
		if dep.java == nil {
			return nil, fmt.Errorf("%s is not a Java library", l)
		}
		deps = append(deps, dep.java)
	}
	return deps, nil
}

// Both classpaths use preorder, but only the compile classpath gives all
// direct dependencies priority over transitive ones. Visit diamonds once.
func javaClasspath(deps []*javaInfo, runtime bool) []*javaInfo {
	seen := make(map[*javaInfo]bool)
	var result []*javaInfo
	var visit func([]*javaInfo)
	visit = func(nodes []*javaInfo) {
		for _, dep := range nodes {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			result = append(result, dep)
			if runtime {
				visit(dep.runtime)
			}
			visit(dep.deps)
		}
	}
	visit(deps)
	return result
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
			tc.home + "/bin/javac", "-J" + javaStartup, "-source", "8", "-target", "8", "-Xlint:-options", "-J-XX:-UsePerfData", "-d", dir, src,
		}},
		action{Inputs: classes, Outputs: []string{tc.boot}, Args: []string{
			tc.home + "/bin/java", javaStartup, "-XX:+IgnoreUnrecognizedVMOptions", "-XX:-UsePerfData",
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
	deps, err := a.javaDeps(l.pkg, r.java.deps)
	if err != nil {
		return target{}, err
	}
	extra, err := a.javaDeps(l.pkg, r.java.runtime)
	if err != nil {
		return target{}, err
	}
	var direct, manifests []string
	for _, dep := range deps {
		// A library used only at runtime never needs its Turbine action.
		if dep.header != nil {
			a.graph.Actions = append(a.graph.Actions, *dep.header)
			dep.header = nil
		}
		direct = append(direct, dep.hjar)
		manifests = append(manifests, dep.jdeps)
	}
	classpath := append([]string(nil), direct...)
	for _, dep := range javaClasspath(deps, false) {
		classpath = append(classpath, dep.hjar)
	}
	classpath = unique(classpath)
	name := l.name
	if r.kind == "java_library" {
		name = "lib" + name
	}
	base := a.binPrefix() + path.Join(l.pkg, name)
	jar := base + ".jar"
	sources := append([]string{"--sources"}, srcs...)
	sources = append(sources, "--javacopts", "-source", "17", "-target", "17")
	sources = append(sources, tc.javac...)
	sources = append(sources, r.java.opts...)
	sources = append(sources, "--", "--target_label", l.String())
	inputs := append([]string{tc.boot}, srcs...)
	outputs := []string{jar, base + "-native-header.jar", jar + "_manifest_proto", base + ".jdeps"}
	jvm := []string{tc.home + "/bin/java"}
	if len(srcs) <= 16 {
		jvm = append(jvm, javaStartup)
	}
	jvm = append(jvm, tc.jvm...)
	args := append(jvm[:len(jvm):len(jvm)], "-jar", tc.tools+"/JavaBuilder_deploy.jar")
	args = append(args,
		"--output", jar, "--native_header_output", outputs[1], "--output_manifest_proto", outputs[2],
		"--compress_jar", "--output_deps_proto", outputs[3], "--bootclasspath", tc.boot, "--system", tc.home)
	args = append(args, sources...)
	args = append(args, "--strict_java_deps", "ERROR")
	if len(direct) > 0 {
		args = append(append(args, "--direct_dependencies"), direct...)
	}
	args = append(args, "--experimental_fix_deps_tool", "add_dep")
	if len(classpath) > 0 {
		args = append(append(args, "--classpath"), classpath...)
	}
	args = append(args, "--reduce_classpath_mode", "JAVABUILDER_REDUCED")
	if len(manifests) > 0 {
		args = append(append(args, "--deps_artifacts"), manifests...)
	}
	full := append(inputs[:len(inputs):len(inputs)], classpath...)
	a.graph.Actions = append(a.graph.Actions, action{Inputs: append(full, manifests...), Outputs: outputs, Args: args})
	if r.kind == "java_library" {
		info := &javaInfo{jar: jar, hjar: base + "-hjar.jar", jdeps: base + "-hjar.jdeps", deps: deps, runtime: extra, data: runtime}
		header := append(jvm, "-Dturbine.ctSymPath="+tc.home+"/lib/ct.sym", "-jar", tc.tools+"/turbine_direct_binary_deploy.jar",
			"--output", info.hjar, "--output_deps", info.jdeps, "--bootclasspath", tc.boot)
		header = append(header, sources...)
		if len(direct) > 0 {
			header = append(append(header, "--classpath"), direct...)
		}
		header = append(header, "--reduce_classpath_mode", "NONE")
		info.header = &action{Inputs: append(inputs, direct...), Outputs: []string{info.hjar, info.jdeps}, Args: header}
		return target{files: []string{jar}, java: info, runfiles: runtime}, nil
	}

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
	jars := []string{jar}
	for _, dep := range javaClasspath(append(extra, deps...), true) {
		jars = append(jars, dep.jar)
		runtime = append(runtime, dep.data...)
	}
	entries := make([]string, len(jars))
	for i, file := range jars {
		entries[i] = "${RUNPATH}" + shortPath(strings.TrimPrefix(file, a.binPrefix()))
	}
	flags := ""
	if a == a.exec {
		flags = "-XX:ErrorFile=/dev/stderr"
	}
	a.graph.Actions = append(a.graph.Actions, action{
		Inputs: []string{javaStub}, Outputs: []string{base},
		Text: &textAction{Substitutions: [][2]string{
			{"%runfiles_manifest_only%", ""}, {"%workspace_prefix%", ws + "/"},
			{"%javabin%", "JAVABIN=${JAVABIN:-${JAVA_RUNFILES}/" + javaRuntime + "/bin/java}"},
			{"%needs_runfiles%", "1"}, {"%set_jacoco_metadata%", ""}, {"%set_jacoco_main_class%", ""},
			{"%set_jacoco_java_runfiles_root%", ""}, {"%java_start_class%", main}, {"%jvm_flags%", flags},
			{"%classpath%", `"` + strings.Join(entries, ":") + `"`},
		}},
	})
	return target{files: []string{base, jar}, programs: []string{base}, runfiles: unique(append(append(runtime, jars...), javaBin))}, nil
}

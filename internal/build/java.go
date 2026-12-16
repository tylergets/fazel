package build

import (
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	javaRuntime = "rules_java~~toolchains~local_jdk"
	javaBin     = "external/" + javaRuntime + "/bin/java"
	javaStub    = "external/bazel_tools/tools/jdk/java_stub_template.txt"
	javaTools   = "rules_java~~toolchains~remote_java_tools"
	javaRunner  = "external/" + javaTools + "/java_tools/Runner_deploy.jar"
	// One-shot compiler processes finish before the optimizing JIT pays off.
	javaStartup = "-XX:TieredStopAtLevel=1"
)

type javaToolchain struct {
	home, tools, boot string
	jvm, javac        stringList
	classes           []string
}

type javaAttrs struct {
	deps, runtime, opts, flags, exports stringList
	plugins, exportedPlugins            stringList
	resources                           labelList
	strip                               *string
	processor, testClass                string
	runner, neverlink                   bool
}

type javaInfo struct {
	jar, hjar, jdeps       string
	deps, runtime, exports []*javaInfo
	plugins                []*javaInfo
	processor              string
	data                   []string
	header                 *action
	importOwner            label
	neverlink              bool
}

func (a *analyzer) javaPlugins(pkg string, labels []string) ([]*javaInfo, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	exec, err := a.execution()
	if err != nil {
		return nil, err
	}
	plugins, err := exec.javaDeps(pkg, labels)
	for _, plugin := range plugins {
		if plugin.processor == "" {
			return nil, fmt.Errorf("expected java_plugin in %v", labels)
		}
	}
	return plugins, err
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

type javaPath int

const (
	javaDirect javaPath = iota
	javaCompile
	javaRun
)

// Exports count as direct deps, including through source-free libraries.
// Preserve preorder and visit shared subgraphs once on each classpath.
func javaClasspath(deps []*javaInfo, mode javaPath) []*javaInfo {
	seen := make(map[*javaInfo]bool)
	var result []*javaInfo
	var visit func([]*javaInfo)
	visit = func(nodes []*javaInfo) {
		for _, dep := range nodes {
			if seen[dep] || mode == javaRun && dep.neverlink {
				continue
			}
			seen[dep] = true
			result = append(result, dep)
			if mode == javaRun {
				visit(dep.runtime)
			}
			if mode != javaDirect {
				visit(dep.deps)
			}
			visit(dep.exports)
		}
	}
	visit(deps)
	return result
}

// Match the Nix Bazel toolchain: local JDK 21 targeting Java 17. Load the
// compiler options from the selected rules_java module once per build.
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
	const pkg = "external/" + repo + "/toolchains"
	base := a.binPrefix() + pkg + "/platformclasspath"
	dir := base + "_classes"
	classes := []string{dir + "/DumpPlatformClassPath.class", dir + "/DumpPlatformClassPath$1.class"}
	// The pinned generator only reads the JDK, independent of compilation
	// mode or configuration. Share its producers, including the large JAR,
	// but publish every configuration's files at Bazel's original paths.
	if tc := a.platformJava; tc != nil {
		if a.graph.Mirrors == nil {
			a.graph.Mirrors = make(map[string]string)
		}
		for i, class := range classes {
			a.graph.Mirrors[class] = tc.classes[i]
		}
		a.graph.Mirrors[base+".jar"] = tc.boot
		a.java = tc
		return tc, nil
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
	r.imports(repo)["remote_java_tools"] = repoImport{name: javaTools}
	r.scopes[javaTools] = r.scopes[repo]
	a.graph.Repositories[javaTools] = &repository{Root: path.Dir(tc.tools)}
	a.graph.Repositories[javaRuntime] = &repository{Root: tc.home}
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
	tc.classes = classes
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
	a.java, a.platformJava = tc, tc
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
	if rel, ok := javaSourcePath(strings.Split(name, "/")); ok {
		return strings.ReplaceAll(rel, "/", "."), nil
	}
	return "", fmt.Errorf("main_class was not provided and cannot be inferred from %s", name)
}

// Bazel's JavaUtil uses the same source roots for main classes and
// resources. A nested src/java directory can itself start a package.
func javaSourcePath(parts []string) (string, bool) {
	for i, part := range parts[:len(parts)-1] {
		switch part {
		case "java", "javatests", "src", "testsrc":
		default:
			continue
		}
		root := i
		if i == 0 || part == "src" {
			for j := i + 1; j+1 < len(parts); j++ {
				if parts[j] != "src" && !(part == "src" && (parts[j] == "java" || parts[j] == "javatests")) {
					continue
				}
				switch parts[j+1] {
				case "com", "net", "org":
					root = j
				default:
					if parts[j] == "src" {
						i = j
					}
				}
				break
			}
		}
		if parts[i] == "src" && i+3 < len(parts) && (parts[i+1] == "main" || parts[i+1] == "test") &&
			(parts[i+2] == "java" || parts[i+2] == "resources") {
			root = i + 2
		}
		return strings.Join(parts[root+1:], "/"), true
	}
	return "", false
}

func javaResourcePath(name string, strip *string) (string, error) {
	if strip != nil {
		if prefix := path.Clean(*strip); prefix != "." {
			rel, ok := strings.CutPrefix(name, prefix+"/")
			if !ok {
				return "", fmt.Errorf("resource_strip_prefix: Resource file '%s' is not under the specified prefix to strip", name)
			}
			return rel, nil
		}
		return name, nil
	}
	parts := strings.Split(name, "/")
	for i := 0; i+3 < len(parts); i++ {
		if parts[i] == "src" && parts[i+2] == "resources" {
			return strings.Join(parts[i+3:], "/"), nil
		}
	}
	if rel, ok := javaSourcePath(parts); ok {
		return rel, nil
	}
	return name, nil
}

// Java Tools builds ijar and singlejar from C++ in the exec configuration.
// Materialize the deferred native link only when a Java action needs it.
func (a *analyzer) javaTool(name string) (string, error) {
	exec, err := a.execution()
	if err != nil {
		return "", err
	}
	const pkg = "external/" + javaTools
	tool, err := exec.resolve(label{pkg, name}, pkg)
	if err != nil {
		return "", err
	}
	if len(tool.programs) != 1 {
		return "", fmt.Errorf("expected an executable %s", name)
	}
	exec.materializeFiles(tool.programs)
	return tool.programs[0], nil
}

type javaResource struct{ file, entry string }

func (a *analyzer) javaResources(l label, j *javaAttrs) ([]javaResource, error) {
	if len(j.resources) == 0 {
		return nil, nil
	}
	// resources is order-independent by label, but each filegroup keeps
	// its own order. The last resource at a given JAR path wins in place.
	labels := make([]label, len(j.resources))
	for i, text := range j.resources {
		dep, err := a.parseLabel(l.pkg, text)
		if err != nil {
			return nil, err
		}
		labels[i] = dep
	}
	slices.SortFunc(labels, compareLabels)
	repo, _ := splitRepository(l.pkg)
	var resources []javaResource
	indices := make(map[string]int)
	for _, dep := range labels {
		t, err := a.resolve(dep, l.pkg)
		if err != nil {
			return nil, err
		}
		for _, file := range a.materialize(t) {
			name, _ := relativeFile(file, a.binPrefix())
			if owner, rel := splitRepository(name); owner == repo {
				name = rel
			}
			entry, err := javaResourcePath(name, j.strip)
			if err != nil {
				return nil, err
			}
			if i, ok := indices[entry]; ok {
				resources[i].file = file
			} else {
				indices[entry] = len(resources)
				resources = append(resources, javaResource{file, entry})
			}
		}
	}
	return resources, nil
}

// Keep the executable (including Java's JVM flags and -jar) inline. The
// compilers read one literal argument per line; SingleJar uses shell quoting.
func javaAction(inputs, outputs, args []string, fixed int, format string) action {
	act := action{Inputs: inputs, Outputs: outputs, Args: args}
	if argvSize(args) > paramLimit(2) {
		act.Args = args[:fixed]
		act.Run = &runAction{DefaultEnv: true, Deferred: []argChunk{{
			At: fixed, Values: args[fixed:], Format: format,
			Param: &paramFile{Reference: argFormat{"@", ""}, Always: true},
		}}}
	}
	return act
}

func (a *analyzer) javaResourceJar(resources []javaResource, classes, jar string) error {
	tool, err := a.javaTool("singlejar_cc_bin")
	if err != nil {
		return err
	}
	inputs := []string{classes, tool}
	args := []string{tool, "--normalize", "--dont_change_compression", "--exclude_build_data",
		"--output", jar, "--sources", classes, "--resources"}
	for _, resource := range resources {
		inputs = append(inputs, resource.file)
		arg := resource.file
		if arg != resource.entry {
			arg += ":" + resource.entry
		}
		args = append(args, arg)
	}
	a.graph.Actions = append(a.graph.Actions, javaAction(inputs, []string{jar}, args, 1, "shell"))
	return nil
}

// Runtime-only imports and annotation processors use full JARs and need
// no interface extraction.
func (a *analyzer) javaHeader(dep *javaInfo) error {
	if dep.header != nil {
		a.graph.Actions = append(a.graph.Actions, *dep.header)
		dep.header = nil
	}
	if dep.importOwner.name == "" || dep.hjar != "" {
		return nil
	}
	ijar, err := a.javaTool("ijar_cc_binary")
	if err != nil {
		return err
	}
	owner := dep.importOwner
	rel, _ := relativeFile(dep.jar, a.binPrefix())
	rel = strings.TrimPrefix(shortPath(rel), "../")
	dep.hjar = a.binPrefix() + path.Join(owner.pkg, "_ijar", owner.name, strings.TrimSuffix(rel, ".jar")+"-ijar.jar")
	stamp := owner.String()
	if repo, sub := splitRepository(owner.pkg); repo != "" {
		stamp = "@" + repo + "//" + sub + ":" + owner.name
	}
	inputs := []string{dep.jar, ijar}
	a.materializeFiles(inputs)
	a.graph.Actions = append(a.graph.Actions, action{
		Inputs: inputs, Outputs: []string{dep.hjar},
		Args: []string{ijar, dep.jar, dep.hjar, "--target_label", stamp},
	})
	return nil
}

func (a *analyzer) compileJava(l label, r *rule, srcs, runtime []string) (target, error) {
	deps, err := a.javaDeps(l.pkg, r.java.deps)
	if err != nil {
		return target{}, err
	}
	extra, err := a.javaDeps(l.pkg, r.java.runtime)
	if err != nil {
		return target{}, err
	}
	exports, err := a.javaDeps(l.pkg, r.java.exports)
	if err != nil {
		return target{}, err
	}
	exported, err := a.javaPlugins(l.pkg, r.java.exportedPlugins)
	if err != nil {
		return target{}, err
	}
	info := &javaInfo{deps: deps, runtime: extra, exports: exports, plugins: exported, data: runtime, processor: r.java.processor}
	if r.kind == "java_import" {
		if len(srcs) == 0 {
			return target{}, fmt.Errorf("java_import requires jars")
		}
		info.importOwner, info.neverlink = l, r.java.neverlink
		for i, jar := range srcs {
			if !strings.HasSuffix(jar, ".jar") {
				return target{}, fmt.Errorf("expected a .jar, got %s", jar)
			}
			if i == 0 {
				info.jar = jar
			} else {
				info.exports = append(info.exports, &javaInfo{jar: jar, importOwner: l})
			}
		}
		return target{files: srcs, java: info, runfiles: runtime}, nil
	}
	if len(srcs) == 0 && len(r.java.resources) == 0 {
		if r.kind == "java_library" || r.kind == "java_plugin" {
			return target{java: info, runfiles: runtime}, nil
		}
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
	if r.java.runner {
		if a.runner == nil {
			a.graph.Sources = append(a.graph.Sources, javaRunner)
			a.runner = &javaInfo{jar: javaRunner, importOwner: label{"external/bazel_tools/tools/jdk", "TestRunner"}}
		}
		deps = append(deps, a.runner)
	}
	plugins, err := a.javaPlugins(l.pkg, r.java.plugins)
	if err != nil {
		return target{}, err
	}
	compile := javaClasspath(deps, javaCompile)
	for _, dep := range compile {
		if err := a.javaHeader(dep); err != nil {
			return target{}, err
		}
	}
	var direct, manifests []string
	for _, dep := range javaClasspath(deps, javaDirect) {
		plugins = append(plugins, dep.plugins...)
		if dep.hjar == "" {
			continue
		}
		direct = append(direct, dep.hjar)
		if dep.jdeps != "" {
			manifests = append(manifests, dep.jdeps)
		}
	}
	direct = unique(direct)
	classpath := append([]string(nil), direct...)
	for _, dep := range compile {
		if dep.hjar != "" {
			classpath = append(classpath, dep.hjar)
		}
	}
	classpath = unique(classpath)
	name := l.name
	if r.kind == "java_library" || r.kind == "java_plugin" {
		name = "lib" + name
	}
	base := a.binPrefix() + path.Join(l.pkg, name)
	jar := base + ".jar"
	classes := jar
	resources, err := a.javaResources(l, r.java)
	if err != nil {
		return target{}, err
	}
	if len(resources) > 0 {
		classes = base + "-class.jar"
	}
	var sources []string
	if len(srcs) > 0 {
		sources = append([]string{"--sources"}, srcs...)
	}
	sources = append(sources, "--javacopts", "-source", "17", "-target", "17")
	sources = append(sources, tc.javac...)
	sources = append(sources, r.java.opts...)
	sources = append(sources, "--", "--target_label", l.String())
	inputs := append([]string{tc.boot}, srcs...)
	outputs := []string{classes, base + "-native-header.jar", jar + "_manifest_proto"}
	jvm := []string{tc.home + "/bin/java"}
	if len(srcs) <= 64 {
		jvm = append(jvm, javaStartup)
	}
	jvm = append(jvm, tc.jvm...)
	args := append(jvm[:len(jvm):len(jvm)], "-jar", tc.tools+"/JavaBuilder_deploy.jar")
	fixed := len(args)
	args = append(args,
		"--output", classes, "--native_header_output", outputs[1], "--output_manifest_proto", outputs[2], "--compress_jar")
	if len(srcs) > 0 {
		outputs = append(outputs, base+".jdeps")
		args = append(args, "--output_deps_proto", outputs[3])
	}
	args = append(args, "--bootclasspath", tc.boot, "--system", tc.home)
	var processorInputs []string
	if len(plugins) != 0 {
		var processors, jars []string
		for _, plugin := range plugins {
			processors = append(processors, plugin.processor)
		}
		for _, dep := range javaClasspath(plugins, javaRun) {
			if dep.jar != "" {
				jars = append(jars, dep.jar)
			}
			processorInputs = append(processorInputs, dep.data...)
		}
		jars = unique(jars)
		processorInputs = append(processorInputs, jars...)
		outputs = append(outputs, base+"-gensrc.jar")
		args = append(args, "--generated_sources_output", base+"-gensrc.jar", "--processorpath")
		args = append(args, jars...)
		args = append(append(args, "--processors"), unique(processors)...)
	}
	args = append(args, sources...)
	args = append(args, "--strict_java_deps", "ERROR")
	if len(direct) > 0 {
		args = append(append(args, "--direct_dependencies"), direct...)
	}
	args = append(args, "--experimental_fix_deps_tool", "add_dep")
	if len(classpath) > 0 {
		args = append(append(args, "--classpath"), classpath...)
	}
	if len(srcs) > 0 {
		args = append(args, "--reduce_classpath_mode", "JAVABUILDER_REDUCED")
	}
	if len(manifests) > 0 {
		args = append(append(args, "--deps_artifacts"), manifests...)
	}
	full := append(inputs[:len(inputs):len(inputs)], classpath...)
	full = append(full, manifests...)
	a.graph.Actions = append(a.graph.Actions, javaAction(unique(append(full, processorInputs...)), outputs, args, fixed, "multiline"))
	if classes != jar {
		if err := a.javaResourceJar(resources, classes, jar); err != nil {
			return target{}, err
		}
	}
	if r.kind == "java_library" || r.kind == "java_plugin" {
		if len(srcs) == 0 {
			info.jar = jar
			return target{files: []string{jar}, java: info, runfiles: runtime}, nil
		}
		info.jar, info.hjar, info.jdeps = jar, base+"-hjar.jar", base+"-hjar.jdeps"
		header := append(jvm, "-Dturbine.ctSymPath="+tc.home+"/lib/ct.sym", "-jar", tc.tools+"/turbine_direct_binary_deploy.jar")
		fixed := len(header)
		header = append(header, "--output", info.hjar, "--output_deps", info.jdeps, "--bootclasspath", tc.boot)
		header = append(header, sources...)
		if len(direct) > 0 {
			header = append(append(header, "--classpath"), direct...)
		}
		header = append(header, "--reduce_classpath_mode", "NONE")
		hjar := javaAction(append(inputs, direct...), []string{info.hjar, info.jdeps}, header, fixed, "multiline")
		info.header = &hjar
		return target{files: []string{jar}, java: info, runfiles: runtime}, nil
	}

	return a.javaLauncher(l, r, srcs, base, jar, append(extra, deps...), runtime)
}

func (a *analyzer) javaLauncher(l label, r *rule, srcs []string, base, jar string, deps []*javaInfo, runtime []string) (target, error) {
	main := r.main
	flags := r.java.flags
	if r.java.runner {
		test := r.java.testClass
		if test == "" {
			var err error
			test, err = javaMain(l, srcs)
			if err != nil {
				return target{}, err
			}
		}
		if !simpleName.MatchString(test) {
			return target{}, fmt.Errorf("unsupported test_class %q", test)
		}
		if main == "" {
			main = "com.google.testing.junit.runner.BazelTestRunner"
		}
		flags = append(flags, "-Djava.security.manager=allow", "-ea", "-Dbazel.test_suite="+test)
	}
	if main == "" {
		var err error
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
	for _, dep := range javaClasspath(deps, javaRun) {
		if dep.jar != "" {
			jars = append(jars, dep.jar)
		}
		runtime = append(runtime, dep.data...)
	}
	jars = unique(jars)
	entries := make([]string, len(jars))
	for i, file := range jars {
		entries[i] = "${RUNPATH}" + shortPath(strings.TrimPrefix(file, a.binPrefix()))
	}
	if a.isExec() {
		flags = append(flags, "-XX:ErrorFile=/dev/stderr")
	}
	a.graph.Actions = append(a.graph.Actions, action{
		Inputs: []string{javaStub}, Outputs: []string{base},
		Text: &textAction{Substitutions: [][2]string{
			{"%runfiles_manifest_only%", ""}, {"%workspace_prefix%", ws + "/"},
			{"%javabin%", "JAVABIN=${JAVABIN:-${JAVA_RUNFILES}/" + javaRuntime + "/bin/java}"},
			{"%needs_runfiles%", "1"}, {"%set_jacoco_metadata%", ""}, {"%set_jacoco_main_class%", ""},
			{"%set_jacoco_java_runfiles_root%", ""}, {"%java_start_class%", main}, {"%jvm_flags%", strings.Join(flags, " ")},
			{"%classpath%", `"` + strings.Join(entries, ":") + `"`},
		}},
	})
	return target{files: []string{base, jar}, programs: []string{base}, runfiles: unique(append(append(runtime, jars...), javaBin))}, nil
}

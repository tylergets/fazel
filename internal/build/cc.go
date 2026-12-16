package build

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

// A C++ target can have thousands of headers and hundreds of sources. Keep
// the ordered list and its action-key digest once per target. The digest
// identifies paths only; dependency masks still select content per object.
type compileHeaders struct {
	names   []string
	virtual map[string]string
	digest  string
	emitted bool
}

func newCompileHeaders(names []string, virtual map[string]string) *compileHeaders {
	var paths any = names
	if len(virtual) > 0 {
		paths = []any{names, virtual}
	}
	return &compileHeaders{names: names, virtual: virtual, digest: cache.Key("header-paths", paths)}
}

func (a *action) inputs(yield func(int, string) bool) {
	for i, name := range a.Inputs {
		if !yield(i, name) {
			return
		}
	}
	if a.headers != nil {
		for i, name := range a.headers.names {
			if !yield(len(a.Inputs)+i, name) {
				return
			}
		}
	}
}

type compileTask struct {
	task   *task
	weight int
}

// Start expensive independent translation units early so smaller compiles
// can fill idle slots toward the end of a build. Use information already
// collected by the input phase, without stat calls or header scans.
func (e *executor) compileWeight(a *action) int {
	src := e.files[a.Inputs[0]]
	size := len(src.data)
	if src.data == nil {
		size = 1 << 20 // streamed sources exceed the small-input budget
	}
	return size + 256*len(a.headers.names)
}

func sortCompiles(compiles []compileTask, jobs int) {
	if len(compiles) > jobs {
		slices.SortStableFunc(compiles, func(a, b compileTask) int {
			return cmp.Compare(b.weight, a.weight)
		})
	}
}

type ccFeatures uint16

const (
	defaultCompileFlags ccFeatures = 1 << iota
	defaultLinkLibs
	supportsStartEndLib
	noCoptsTokenization
	layeringCheck
	parseHeaders
	headerModules
	warningsAsErrors
	randomSeed
	stripDebugSymbols
	modernGCC // rules_cc's Bazel 9 toolchain uses C++17 and a different flag order.
	useHeaderModules
	gccDefaults = defaultCompileFlags | defaultLinkLibs | supportsStartEndLib | randomSeed | stripDebugSymbols
)

var featureNames = map[string]ccFeatures{
	"default_compile_flags": defaultCompileFlags, "default_link_libs": defaultLinkLibs,
	"supports_start_end_lib": supportsStartEndLib, "no_copts_tokenization": noCoptsTokenization,
	"layering_check": layeringCheck, "parse_headers": parseHeaders, "header_modules": headerModules,
	"use_header_modules":       useHeaderModules,
	"treat_warnings_as_errors": warningsAsErrors, "random_seed": randomSeed, "strip_debug_symbols": stripDebugSymbols,
}

type featureRequests struct{ enabled, disabled ccFeatures }

func (r featureRequests) names(disabled bool) *starlark.List {
	bits := r.enabled
	if disabled {
		bits = r.disabled
	}
	var names stringList
	for name, bit := range featureNames {
		if bits&bit != 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names.list()
}

func parseFeatures(features []string) (featureRequests, error) {
	var requests featureRequests
	for _, feature := range features {
		name, off := strings.CutPrefix(feature, "-")
		bit := featureNames[name]
		if bit == 0 {
			return requests, fmt.Errorf("unsupported feature %q", feature)
		}
		if off {
			requests.disabled |= bit
		} else {
			requests.enabled |= bit
		}
	}
	return requests, nil
}

// AddFeature applies one --features argument. Command-line exclusions
// take precedence even over an explicit request on the target.
func (o *Options) AddFeature(feature string) error {
	r, err := parseFeatures([]string{feature})
	o.features.enabled |= r.enabled
	o.features.disabled |= r.disabled
	return err
}

// ctx.features lists explicit requests, not the toolchain's defaults.
func (a *analyzer) featureRequests(pkg string, target featureRequests) featureRequests {
	base := a.files[pkg].features
	off := (base.disabled &^ target.enabled) | target.disabled | a.opts.features.disabled
	on := (base.enabled | target.enabled | a.opts.features.enabled) &^ off
	return featureRequests{on, off}
}

func (a *analyzer) ccFeatures(pkg string, opts *ccAttrs) ccFeatures {
	r := a.featureRequests(pkg, opts.features)
	return (gccDefaults | r.enabled) &^ r.disabled
}

// Native compilation and Starlark compile variables use the same GCC
// features. The caller supplies include paths, defines and user flags.
func gccCompileFlags(args []string, mode string, features ccFeatures, cxx, pic bool, obj, depfile string) []string {
	if features&defaultCompileFlags != 0 {
		args = append(args, "-U_FORTIFY_SOURCE", "-fstack-protector", "-Wall", "-Wunused-but-set-parameter", "-Wno-free-nonheap-object", "-fno-omit-frame-pointer")
		switch mode {
		case "opt":
			args = append(args, "-g0", "-O2", "-D_FORTIFY_SOURCE=1", "-DNDEBUG", "-ffunction-sections", "-fdata-sections")
		case "dbg":
			args = append(args, "-g")
		}
		if cxx && features&modernGCC != 0 {
			args = append(args, "-std=c++17")
		} else if cxx {
			args = append(args, "-std=c++14")
		}
	}
	if depfile != "" {
		args = append(args, "-MD", "-MF", depfile)
	}
	if obj != "" && features&randomSeed != 0 {
		args = append(args, "-frandom-seed="+obj)
	}
	if pic {
		args = append(args, "-fPIC")
	}
	return args
}

func gccCompileFiles(args []string, features ccFeatures, src, obj string) []string {
	if features&modernGCC == 0 {
		args = gccUnfilteredFlags(args, features)
	}
	if src != "" {
		args = append(args, "-c", src)
	}
	if obj != "" {
		args = append(args, "-o", obj)
	}
	if features&modernGCC != 0 {
		args = gccUnfilteredFlags(args, features)
	}
	return args
}

func gccUnfilteredFlags(args []string, features ccFeatures) []string {
	args = append(args, "-fno-canonical-system-headers", "-Wno-builtin-macro-redefined", `-D__DATE__="redacted"`, `-D__TIMESTAMP__="redacted"`, `-D__TIME__="redacted"`)
	if features&warningsAsErrors != 0 {
		args = append(args, "-Werror")
	}
	return args
}

type ccAttrs struct {
	features                                                     featureRequests
	textual                                                      stringList
	linkerInputs                                                 stringList
	linkFiles                                                    *fileSet
	alwayslink                                                   starlark.Value
	hdrs, deps, copts, linkopts, includes, defines, localDefines stringList
	strip, prefix                                                string
	linkstatic                                                   starlark.Value
}

func (c *ccAttrs) params() []any {
	return []any{"hdrs?", (*labelList)(&c.hdrs), "deps?", (*labelList)(&c.deps), "copts?", &c.copts, "linkopts?", &c.linkopts,
		"includes?", &c.includes, "defines?", &c.defines, "local_defines?", &c.localDefines,
		"strip_include_prefix?", &c.strip, "include_prefix?", &c.prefix, "linkstatic?", &c.linkstatic,
		"textual_hdrs?", (*labelList)(&c.textual), "alwayslink?", &c.alwayslink,
		"additional_linker_inputs?", (*labelList)(&c.linkerInputs)}
}

// Keep the dependency DAG rather than copying the full link closure into
// every library. Consumers propagate only compilation inputs, not sources.
type ccInfo struct {
	owner                             label
	forward                           *ccInfo // link-only edge, e.g. PyCcLinkParamsInfo
	compileFrom                       *ccInfo // forwarded independently of the link context
	compilation                       starlark.StringDict
	customCompilation                 bool
	bin                               string
	localDefines                      stringList
	textualCount, directDeps          int
	linkInputs                        *fileSet
	linkFiles                         *fileSet
	alwayslink                        bool
	features                          ccFeatures
	archive                           string
	variants                          *ccVariants
	virtual                           map[string]string
	headers, flags, objects, linkopts []string
	srcHeaders, exportFlags           []string
	deps                              []*ccInfo
}

// Native links use the primary archive and objects on ccInfo. Starlark
// consumers can also select a PIC archive or a shared library explicitly.
type ccVariants struct {
	picArchive, shared, solib string
	picObjects                []string
}

// Keep direct inputs on each library, even if it compiles its own sources.
// Walking each dependency once avoids concatenating many copies of a common
// library's entire header closure before deduplication. Preserve the order:
// direct headers and quote paths, deps, then src headers and defines/includes.
func (c *ccInfo) collectInputs() (headers, flags []string, virtual map[string]string) {
	seen := make(map[*ccInfo]bool)
	var visit func(*ccInfo)
	visit = func(dep *ccInfo) {
		if seen[dep] {
			return
		}
		seen[dep] = true
		if dep.compileFrom != nil {
			visit(dep.compileFrom)
			return
		}
		if dep.customCompilation {
			headers, flags = dep.appendCompilationInputs(headers, flags)
			return
		}
		headers = append(headers, dep.headers...)
		flags = append(flags, dep.flags...)
		for alias, source := range dep.virtual {
			if virtual == nil {
				virtual = make(map[string]string)
			}
			virtual[alias] = source
		}
		for _, child := range dep.deps {
			visit(child)
		}
		headers = append(headers, dep.srcHeaders...)
		flags = append(flags, dep.exportFlags...)
	}
	visit(c)
	return unique(headers), unique(flags), virtual
}

// Reverse postorder gives dependents before dependencies, even in diamonds.
func (c *ccInfo) linkOrder() []*ccInfo {
	var order []*ccInfo
	seen := map[*ccInfo]bool{}
	var visit func(*ccInfo)
	visit = func(dep *ccInfo) {
		if seen[dep] {
			return
		}
		seen[dep] = true
		for i := len(dep.deps) - 1; i >= 0; i-- {
			visit(dep.deps[i])
		}
		if dep.forward != nil {
			visit(dep.forward)
		}
		order = append(order, dep)
	}
	visit(c)
	slices.Reverse(order)
	return order[1:]
}

func (a *analyzer) compile(l label, r *rule, srcs, hdrs, textual, runtimeFiles []string, deps []*ccInfo) (target, error) {
	binPrefix := a.binPrefix()
	opts := r.cc
	features := a.ccFeatures(l.pkg, opts)
	// The local GCC link actions imply this feature even in modes that
	// don't set the strip variable. Other toolchains may disable it.
	if features&stripDebugSymbols == 0 {
		return target{}, fmt.Errorf("the GCC toolchain unconditionally implies feature %q", "strip_debug_symbols")
	}
	info := &ccInfo{owner: l, bin: strings.TrimSuffix(binPrefix, "/"), localDefines: opts.localDefines,
		headers: append(hdrs, textual...), textualCount: len(textual), linkopts: opts.linkopts, linkFiles: opts.linkFiles, features: features, deps: deps}
	info.alwayslink = opts.alwayslink != nil && bool(opts.alwayslink.Truth())
	var links runfileLinks
	repo, _ := splitRepository(l.pkg)
	if repo != "" {
		root := "external/" + repo
		info.flags = append(info.flags, "-iquote"+root, "-iquote"+path.Join(binPrefix, root))
	}
	if opts.strip != "" || opts.prefix != "" {
		if err := info.mapHeaders(binPrefix, l, opts, info.headers); err != nil {
			return target{}, err
		}
		// Only consumers requesting the virtual Files through CcInfo need
		// standalone symlinks. Native compiles stage their own include tree.
		for alias, source := range info.virtual {
			if err := a.deferAction(action{Link: fileLink, Inputs: []string{source}, Outputs: []string{alias}}); err != nil {
				return target{}, err
			}
		}
	}
	for _, dep := range opts.deps {
		d, err := a.parseLabel(l.pkg, dep)
		if err != nil {
			return target{}, err
		}
		t, err := a.resolve(d, l.pkg)
		if err != nil {
			return target{}, err
		}
		if t.cc == nil {
			return target{}, fmt.Errorf("%s does not provide C/C++ headers and libraries", d)
		}
		info.deps = append(info.deps, t.cc)
		runtimeFiles = append(runtimeFiles, t.runfiles...)
		if err := links.merge(t.links); err != nil {
			return target{}, err
		}
	}
	for _, d := range opts.defines {
		info.exportFlags = append(info.exportFlags, "-D"+d)
	}
	for _, dir := range opts.includes {
		base := path.Join(l.pkg, dir)
		info.exportFlags = append(info.exportFlags, "-isystem"+base, "-isystem"+path.Join(binPrefix, base))
	}
	var sources []string
	count := make(map[string]int)
	for _, file := range srcs {
		switch path.Ext(file) {
		case ".c", ".cc", ".cxx", ".cpp", ".C", ".s", ".S":
			sources = append(sources, file)
			count[strings.TrimSuffix(path.Base(file), path.Ext(file))]++
		case ".h", ".hh", ".hpp", ".hxx", ".inc", ".inl", ".ipp", ".tcc":
			info.srcHeaders = append(info.srcHeaders, file)
		default:
			return target{}, fmt.Errorf("unsupported C/C++ source %s", file)
		}
	}
	var includes, flags []string
	var virtual map[string]string
	if len(sources) != 0 {
		includes, flags, virtual = info.collectInputs()
	}
	var headers *compileHeaders
	compileObject := func(i int, src string, pic bool) action {
		stem := strings.TrimSuffix(path.Base(src), path.Ext(src))
		if count[stem] > 1 {
			stem = fmt.Sprintf("%d/%s", i, stem)
		}
		if pic {
			stem += ".pic"
		}
		obj := binPrefix + path.Join(l.pkg, "_objs", l.name, stem+".o")
		ext := path.Ext(src)
		cxx := ext != ".c" && ext != ".s" && ext != ".S"
		args := gccCompileFlags([]string{"gcc"}, a.opts.Mode, features, cxx, pic, obj, "")
		args = append(args, "-iquote", ".", "-iquote", strings.TrimSuffix(binPrefix, "/"))
		args = append(args, flags...)
		for _, d := range opts.localDefines {
			args = append(args, "-D"+d)
		}
		if cxx {
			args = append(args, a.opts.Cxxopts...)
		}
		args = append(args, opts.copts...)
		var depfile string
		if len(includes) > 0 && path.Ext(src) != ".s" {
			if headers == nil {
				headers = newCompileHeaders(includes, virtual)
			}
			depfile = strings.TrimSuffix(obj, ".o") + ".d"
			// -MD includes project headers under -isystem, unlike -MMD.
			args = append(args, "-MD", "-MF", depfile)
		}
		args = gccCompileFiles(args, features, src, obj)
		act := action{Inputs: []string{src}, Outputs: []string{obj}, Args: args, Depfile: depfile}
		if depfile != "" {
			act.headers = headers
		} else {
			act.Inputs = append(act.Inputs, includes...)
		}
		return act
	}
	for i, src := range sources {
		build := compileObject(i, src, a.opts.Mode != "opt")
		// A provider can inspect headers or linker inputs without consuming
		// the objects. Let the selected archive or executable pull them in.
		if err := a.deferAction(build); err != nil {
			return target{}, err
		}
		info.objects = append(info.objects, build.Outputs[0])
	}
	if r.kind == "cc_library" || r.kind == "cc_proto_library" {
		t := target{cc: info, runfiles: unique(runtimeFiles), links: links}
		if len(info.objects) > 0 {
			base := binPrefix + path.Join(l.pkg, "lib"+l.name)
			archive := func(name string, objects []string) error {
				t.files = append(t.files, name)
				args := append([]string{"ar", "rcsD", name}, objects...)
				return a.deferAction(action{Inputs: objects, Outputs: []string{name}, Args: args})
			}
			suffix := ".a"
			if info.alwayslink {
				suffix = ".lo"
			}
			info.archive = base + suffix
			if err := archive(info.archive, info.objects); err != nil {
				return target{}, err
			}
			// Optimized executables use non-PIC objects. Compile the second
			// variant only when an output that needs it is requested.
			pic := *info
			info.variants = &ccVariants{picArchive: info.archive, picObjects: info.objects}
			if a.opts.Mode == "opt" {
				pic.objects = nil
				for i, src := range sources {
					build := compileObject(i, src, true)
					if err := a.deferAction(build); err != nil {
						return target{}, err
					}
					pic.objects = append(pic.objects, build.Outputs[0])
				}
				info.variants.picArchive = base + ".pic" + suffix
				info.variants.picObjects = pic.objects
				if err := archive(info.variants.picArchive, pic.objects); err != nil {
					return target{}, err
				}
			}
			if opts.linkstatic == nil || !opts.linkstatic.Truth() {
				shared := base + ".so"
				t.files = append(t.files, shared)
				if err := a.deferAction(a.link(shared, &pic, true)); err != nil {
					return target{}, err
				}
				info.variants.shared = shared
				info.variants.solib = solibPath(binPrefix, shared)
				if err := a.deferAction(action{Link: fileLink, Inputs: []string{shared}, Outputs: []string{info.variants.solib}}); err != nil {
					return target{}, err
				}
			}
		}
		return t, nil
	}
	bin := binPrefix + path.Join(l.pkg, l.name)
	// Rules can declare an executable tool but use it only on some
	// platforms (e.g. rules_python's Windows launcher maker).
	if err := a.deferAction(a.link(bin, info, false)); err != nil {
		return target{}, err
	}
	return target{files: []string{bin}, programs: []string{bin}, runfiles: unique(runtimeFiles), links: links}, nil
}

func (a *analyzer) link(bin string, info *ccInfo, shared bool) action {
	args := []string{"gcc"}
	if shared {
		args = append(args, "-shared")
	}
	args = append(args, "-o", bin)
	if a.opts.Mode == "fastbuild" || a.isExec() {
		args = append(args, "-Wl,-S")
	}
	args = appendGCCLinkFlags(args, "", a.opts.Mode == "opt")
	args = append(args, info.objects...)
	objects := slices.Clone(info.objects)
	var order []*ccInfo
	if !shared {
		order = info.linkOrder()
	}
	for _, dep := range order {
		if len(dep.objects) == 0 && dep.archive == "" {
			continue
		}
		// The consuming link selects archives or object groups, irrespective
		// of the feature requests on the libraries themselves.
		if len(dep.objects) == 0 || info.features&supportsStartEndLib == 0 {
			objects = append(objects, dep.archive)
			if dep.alwayslink {
				args = append(args, "-Wl,-whole-archive", dep.archive, "-Wl,-no-whole-archive")
			} else {
				args = append(args, dep.archive)
			}
			continue
		}
		objects = append(objects, dep.objects...)
		if dep.alwayslink {
			args = append(args, dep.objects...)
			continue
		}
		args = append(args, "-Wl,--start-lib")
		args = append(args, dep.objects...)
		args = append(args, "-Wl,--end-lib")
	}
	args = append(args, info.linkopts...)
	// Linker scripts and other extra inputs are staged and hashed but only
	// appear on the command line where the rule's linkopts reference them.
	objectCount := len(objects)
	if info.linkFiles != nil {
		objects = info.linkFiles.appendNames(objects)
	}
	for _, dep := range order {
		args = append(args, dep.linkopts...)
		if dep.linkFiles != nil {
			objects = dep.linkFiles.appendNames(objects)
		}
	}
	args = appendGCCLinkLibs(args, info.features)
	if len(objects) > objectCount {
		objects = unique(objects)
	}
	return action{Inputs: objects, Outputs: []string{bin}, Args: args}
}

func appendGCCLinkFlags(args []string, toolDir string, opt bool) []string {
	args = append(args, "-fuse-ld=gold")
	if toolDir != "" {
		args = append(args, "-B"+toolDir)
	}
	args = append(args, "-Wl,-no-as-needed", "-Wl,-z,relro,-z,now", "-pass-exit-codes")
	if opt {
		args = append(args, "-Wl,--gc-sections")
	}
	return args
}

func appendGCCLinkLibs(args []string, features ccFeatures) []string {
	if features&defaultLinkLibs != 0 {
		args = append(args, "-Wl,--push-state,-as-needed", "-lstdc++", "-Wl,--pop-state", "-Wl,--push-state,-as-needed", "-lm", "-Wl,--pop-state")
	}
	if features&warningsAsErrors != 0 {
		args = append(args, "-Wl,-fatal-warnings")
	}
	return args
}

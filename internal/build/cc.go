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

func queueCompiles(ready chan<- *task, compiles []compileTask, jobs int) {
	if len(compiles) > jobs {
		slices.SortStableFunc(compiles, func(a, b compileTask) int {
			return cmp.Compare(b.weight, a.weight)
		})
	}
	for _, c := range compiles {
		ready <- c.task
	}
}

type ccAttrs struct {
	noDefaultLibs                                                bool
	textual                                                      stringList
	alwayslink                                                   starlark.Value
	hdrs, deps, copts, linkopts, includes, defines, localDefines stringList
	strip, prefix                                                string
	linkstatic                                                   starlark.Value
}

func (c *ccAttrs) params() []any {
	return []any{"hdrs?", &c.hdrs, "deps?", &c.deps, "copts?", &c.copts, "linkopts?", &c.linkopts,
		"includes?", &c.includes, "defines?", &c.defines, "local_defines?", &c.localDefines,
		"strip_include_prefix?", &c.strip, "include_prefix?", &c.prefix, "linkstatic?", &c.linkstatic,
		"textual_hdrs?", &c.textual, "alwayslink?", &c.alwayslink}
}

// Keep the dependency DAG rather than copying the full link closure into
// every library. Consumers propagate only compilation inputs, not sources.
type ccInfo struct {
	alwayslink, noDefaultLibs         bool
	virtual                           map[string]string
	headers, flags, objects, linkopts []string
	srcHeaders, exportFlags           []string
	deps                              []*ccInfo
	outputs                           []action
}

// A header-only library forwards its inputs without ever needing a flat
// list. Walk overlapping subgraphs just once per compiling target. Preserve
// the order: direct headers and quote paths, deps, then headers from srcs
// and the target's defines/includes. Compiled deps already have flat lists.
func (c *ccInfo) collectInputs() {
	seen := make(map[*ccInfo]bool)
	var visit func(*ccInfo)
	visit = func(dep *ccInfo) {
		if seen[dep] {
			return
		}
		seen[dep] = true
		c.headers = append(c.headers, dep.headers...)
		c.flags = append(c.flags, dep.flags...)
		for alias, source := range dep.virtual {
			if c.virtual == nil {
				c.virtual = make(map[string]string)
			}
			c.virtual[alias] = source
		}
		if len(dep.objects) == 0 {
			for _, child := range dep.deps {
				visit(child)
			}
			c.headers = append(c.headers, dep.srcHeaders...)
			c.flags = append(c.flags, dep.exportFlags...)
		}
	}
	for _, dep := range c.deps {
		visit(dep)
	}
	c.headers = unique(append(c.headers, c.srcHeaders...))
	c.flags = unique(append(c.flags, c.exportFlags...))
	c.srcHeaders, c.exportFlags = nil, nil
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
		order = append(order, dep)
	}
	visit(c)
	slices.Reverse(order)
	return order[1:]
}

func (a *analyzer) compile(l label, r *rule, srcs, hdrs, runtimeFiles []string, deps []*ccInfo) (target, error) {
	binPrefix := a.binPrefix()
	opts := r.cc
	info := &ccInfo{headers: hdrs, linkopts: opts.linkopts, noDefaultLibs: opts.noDefaultLibs, deps: deps}
	info.alwayslink = opts.alwayslink != nil && bool(opts.alwayslink.Truth())
	repo, _ := splitRepository(l.pkg)
	if repo != "" {
		root := "external/" + repo
		info.flags = append(info.flags, "-iquote"+root, "-iquote"+path.Join(binPrefix, root))
	}
	if opts.strip != "" || opts.prefix != "" {
		if err := info.mapHeaders(binPrefix, l, opts, hdrs); err != nil {
			return target{}, err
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
	if len(sources) != 0 {
		info.collectInputs()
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
		args := []string{"gcc", "-U_FORTIFY_SOURCE", "-fstack-protector", "-Wall", "-Wunused-but-set-parameter", "-Wno-free-nonheap-object", "-fno-omit-frame-pointer"}
		switch a.opts.Mode {
		case "opt":
			args = append(args, "-g0", "-O2", "-D_FORTIFY_SOURCE=1", "-DNDEBUG", "-ffunction-sections", "-fdata-sections")
		case "dbg":
			args = append(args, "-g")
		}
		if ext := path.Ext(src); ext != ".c" && ext != ".s" && ext != ".S" {
			args = append(args, "-std=c++14")
		}
		args = append(args, "-frandom-seed="+obj)
		if pic {
			args = append(args, "-fPIC")
		}
		args = append(args, "-iquote", ".", "-iquote", strings.TrimSuffix(binPrefix, "/"))
		args = append(args, info.flags...)
		for _, d := range opts.localDefines {
			args = append(args, "-D"+d)
		}
		if ext := path.Ext(src); ext != ".c" && ext != ".s" && ext != ".S" {
			args = append(args, a.opts.Cxxopts...)
		}
		args = append(args, opts.copts...)
		var depfile string
		if len(info.headers) > 0 && path.Ext(src) != ".s" {
			if headers == nil {
				headers = newCompileHeaders(info.headers, info.virtual)
			}
			depfile = strings.TrimSuffix(obj, ".o") + ".d"
			// -MD includes project headers under -isystem, unlike -MMD.
			args = append(args, "-MD", "-MF", depfile)
		}
		args = append(args, "-fno-canonical-system-headers", "-Wno-builtin-macro-redefined", `-D__DATE__="redacted"`, `-D__TIMESTAMP__="redacted"`, `-D__TIME__="redacted"`, "-c", src, "-o", obj)
		act := action{Inputs: []string{src}, Outputs: []string{obj}, Args: args, Depfile: depfile}
		if depfile != "" {
			act.headers = headers
		} else {
			act.Inputs = append(act.Inputs, info.headers...)
		}
		return act
	}
	for i, src := range sources {
		build := compileObject(i, src, a.opts.Mode != "opt")
		// A proto aspect needs generated dependency headers, but not the
		// corresponding objects until they are archived or linked.
		if r.kind == "cc_proto_library" {
			a.producers[build.Outputs[0]] = &build
		} else {
			a.graph.Actions = append(a.graph.Actions, build)
		}
		info.objects = append(info.objects, build.Outputs[0])
	}
	if r.kind == "cc_library" || r.kind == "cc_proto_library" {
		t := target{cc: info, runfiles: unique(runtimeFiles)}
		if len(info.objects) > 0 {
			base := binPrefix + path.Join(l.pkg, "lib"+l.name)
			archive := func(name string, objects []string) {
				t.files = append(t.files, name)
				args := append([]string{"ar", "rcsD", name}, objects...)
				info.outputs = append(info.outputs, action{Inputs: objects, Outputs: []string{name}, Args: args})
			}
			suffix := ".a"
			if info.alwayslink {
				suffix = ".lo"
			}
			archive(base+suffix, info.objects)
			// Optimized executables use non-PIC objects. Only compile a
			// second variant if the standalone library is requested.
			pic := *info
			if a.opts.Mode == "opt" {
				pic.objects = nil
				for i, src := range sources {
					build := compileObject(i, src, true)
					info.outputs = append(info.outputs, build)
					pic.objects = append(pic.objects, build.Outputs[0])
				}
				archive(base+".pic"+suffix, pic.objects)
			}
			if opts.linkstatic == nil || !opts.linkstatic.Truth() {
				shared := base + ".so"
				t.files = append(t.files, shared)
				info.outputs = append(info.outputs, a.link(shared, &pic, true))
			}
		}
		return t, nil
	}
	bin := binPrefix + path.Join(l.pkg, l.name)
	link := a.link(bin, info, false)
	if len(a.producers) != 0 {
		a.materializeFiles(link.Inputs)
	}
	a.graph.Actions = append(a.graph.Actions, link)
	return target{files: []string{bin}, programs: []string{bin}, runfiles: unique(runtimeFiles)}, nil
}

func (a *analyzer) link(bin string, info *ccInfo, shared bool) action {
	args := []string{"gcc"}
	if shared {
		args = append(args, "-shared")
	}
	args = append(args, "-o", bin)
	if a.opts.Mode == "fastbuild" || a == a.exec {
		args = append(args, "-Wl,-S")
	}
	args = append(args, "-fuse-ld=gold", "-Wl,-no-as-needed", "-Wl,-z,relro,-z,now", "-pass-exit-codes")
	if a.opts.Mode == "opt" {
		args = append(args, "-Wl,--gc-sections")
	}
	args = append(args, info.objects...)
	objects := slices.Clone(info.objects)
	var order []*ccInfo
	if !shared {
		order = info.linkOrder()
	}
	for _, dep := range order {
		if len(dep.objects) == 0 {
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
	for _, dep := range order {
		args = append(args, dep.linkopts...)
	}
	if !info.noDefaultLibs {
		args = append(args, "-Wl,--push-state,-as-needed", "-lstdc++", "-Wl,--pop-state", "-Wl,--push-state,-as-needed", "-lm", "-Wl,--pop-state")
	}
	return action{Inputs: objects, Outputs: []string{bin}, Args: args}
}

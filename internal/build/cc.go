package build

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

type ccAttrs struct {
	hdrs, deps, copts, linkopts, includes, defines, localDefines stringList
	strip                                                        string
	linkstatic                                                   starlark.Value
}

func (c *ccAttrs) params() []any {
	return []any{"hdrs?", &c.hdrs, "deps?", &c.deps, "copts?", &c.copts, "linkopts?", &c.linkopts,
		"includes?", &c.includes, "defines?", &c.defines, "local_defines?", &c.localDefines,
		"strip_include_prefix?", &c.strip, "linkstatic?", &c.linkstatic}
}

// Keep the dependency DAG rather than copying the full link closure into
// every library. Consumers propagate only compilation inputs, not sources.
type ccInfo struct {
	headers, flags, objects, linkopts []string
	deps                              []*ccInfo
	outputs                           []action
}

// A binary links the original objects, so producing a library's standalone
// .a and .so is necessary only when something requests those files.
func (a *analyzer) materialize(t target) {
	if t.cc != nil {
		a.graph.Actions = append(a.graph.Actions, t.cc.outputs...)
		t.cc.outputs = nil
	}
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

func (a *analyzer) compile(l label, r *rule, srcs, hdrs, runtimeFiles []string) (target, error) {
	binPrefix := a.opts.binPrefix()
	opts := r.cc
	info := &ccInfo{headers: hdrs, linkopts: opts.linkopts}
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
		info.headers = append(info.headers, t.cc.headers...)
		info.flags = append(info.flags, t.cc.flags...)
	}
	for _, d := range opts.defines {
		info.flags = append(info.flags, "-D"+d)
	}
	for _, dir := range opts.includes {
		base := path.Join(l.pkg, dir)
		info.flags = append(info.flags, "-isystem"+base, "-isystem"+path.Join(binPrefix, base))
	}
	if opts.strip != "" {
		base := path.Join(l.pkg, opts.strip)
		if strings.HasPrefix(opts.strip, "/") {
			base = strings.TrimPrefix(opts.strip, "/")
		}
		info.flags = append(info.flags, "-I"+base, "-I"+path.Join(binPrefix, base))
	}
	info.flags = unique(info.flags)
	var sources []string
	count := make(map[string]int)
	for _, file := range srcs {
		switch path.Ext(file) {
		case ".c", ".cc", ".cxx", ".cpp", ".C", ".s", ".S":
			sources = append(sources, file)
			count[strings.TrimSuffix(path.Base(file), path.Ext(file))]++
		case ".h", ".hh", ".hpp", ".hxx", ".inc", ".inl", ".ipp", ".tcc":
			info.headers = append(info.headers, file)
		default:
			return target{}, fmt.Errorf("unsupported C/C++ source %s", file)
		}
	}
	info.headers = unique(info.headers)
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
		args = append(args, opts.copts...)
		var depfile string
		if len(info.headers) > 0 && path.Ext(src) != ".s" && path.Ext(src) != ".S" {
			depfile = strings.TrimSuffix(obj, ".o") + ".d"
			// -MD includes project headers under -isystem, unlike -MMD.
			args = append(args, "-MD", "-MF", depfile)
		}
		args = append(args, "-fno-canonical-system-headers", "-Wno-builtin-macro-redefined", `-D__DATE__="redacted"`, `-D__TIMESTAMP__="redacted"`, `-D__TIME__="redacted"`, "-c", src, "-o", obj)
		return action{Inputs: append([]string{src}, info.headers...), Outputs: []string{obj}, Args: args, Depfile: depfile}
	}
	for i, src := range sources {
		build := compileObject(i, src, a.opts.Mode != "opt")
		a.graph.Actions = append(a.graph.Actions, build)
		info.objects = append(info.objects, build.Outputs[0])
	}
	if r.kind == "cc_library" {
		t := target{cc: info, runfiles: unique(runtimeFiles)}
		if len(info.objects) > 0 {
			base := binPrefix + path.Join(l.pkg, "lib"+l.name)
			archive := func(name string, objects []string) {
				t.files = append(t.files, name)
				args := append([]string{"ar", "rcsD", name}, objects...)
				info.outputs = append(info.outputs, action{Inputs: objects, Outputs: []string{name}, Args: args})
			}
			archive(base+".a", info.objects)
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
				archive(base+".pic.a", pic.objects)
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
	a.graph.Actions = append(a.graph.Actions, a.link(bin, info, false))
	return target{files: []string{bin}, programs: []string{bin}, runfiles: unique(runtimeFiles)}, nil
}

func (a *analyzer) link(bin string, info *ccInfo, shared bool) action {
	args := []string{"gcc"}
	if shared {
		args = append(args, "-shared")
	}
	args = append(args, "-o", bin)
	if a.opts.Mode == "fastbuild" {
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
		args = append(args, "-Wl,--start-lib")
		args = append(args, dep.objects...)
		args = append(args, "-Wl,--end-lib")
	}
	args = append(args, info.linkopts...)
	for _, dep := range order {
		args = append(args, dep.linkopts...)
	}
	args = append(args, "-Wl,--push-state,-as-needed", "-lstdc++", "-Wl,--pop-state", "-Wl,--push-state,-as-needed", "-lm", "-Wl,--pop-state")
	return action{Inputs: objects, Outputs: []string{bin}, Args: args}
}

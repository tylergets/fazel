package build

import (
	"fmt"
	"os"
	"path"
	"strings"
)

type protoAttrs struct {
	deps, exports stringList
	strip, prefix string
}

// Keep the aspect result on the configured proto_library. Several wrappers
// and diamonds in the import graph can all share one generation action.
type protoInfo struct {
	owner                      label
	deps                       []*protoInfo
	srcs, imports, direct      []string
	descriptor, outRoot, strip string
	cpp                        *target
}

type protoToolchain struct {
	protoc, pkg string
	runtime     *ccInfo
	excluded    map[label]bool
}

func (a *analyzer) protoTools() (*protoToolchain, error) {
	if a.protobuf != nil {
		return a.protobuf, nil
	}
	r, err := a.resolver()
	if err != nil {
		return nil, err
	}
	root := os.Getenv("FAZEL_PROTOBUF")
	protobuf := r.moduleRepo("protobuf")
	if override := r.overrides[protobuf]; override != "" {
		a.graph.RepoEnv["FAZEL_PROTOBUF_27"] = environmentKey("FAZEL_PROTOBUF_27")
		if override == os.Getenv("FAZEL_PROTOBUF_27") {
			root = override
		}
	}
	if !path.IsAbs(root) {
		return nil, fmt.Errorf("set FAZEL_PROTOBUF to the pinned protobuf toolchain")
	}
	a.graph.RepoEnv["FAZEL_PROTOBUF"] = environmentKey("FAZEL_PROTOBUF")
	// Reuse an explicit local override for imports of well-known types.
	// Otherwise keep the toolchain private: visiting a proto_library must
	// never replace a module selected by the workspace.
	repo := r.moduleRepo("fazel") + r.separator + "toolchains" + r.separator + "protobuf"
	if r.overrides[protobuf] == root {
		repo = protobuf
	}
	a.graph.Repositories[repo] = &repository{Root: root}
	a.protobuf = &protoToolchain{protoc: path.Join(root, "protoc"), pkg: "external/" + repo}
	if a.producers == nil {
		a.producers = make(map[string]*action)
	}
	return a.protobuf, nil
}

// Descriptor-only builds don't load or hash the C++ runtime.
func (tc *protoToolchain) loadRuntime(a *analyzer) error {
	if tc.runtime != nil {
		return nil
	}
	f, err := a.load(tc.pkg)
	if err != nil {
		return err
	}
	r := f.rules["cc_toolchain"]
	if r == nil || r.kind != "proto_lang_toolchain" || r.cmd != "--cpp_out=$(OUT)" {
		return fmt.Errorf("expected a C++ proto toolchain in %s", tc.pkg)
	}
	tc.excluded = make(map[label]bool)
	for _, text := range r.proto.deps {
		l, err := a.parseLabel(tc.pkg, text)
		if err != nil {
			return err
		}
		tc.excluded[l] = true
	}
	l, err := a.parseLabel(tc.pkg, r.actual)
	if err != nil {
		return err
	}
	t, err := a.resolve(l, tc.pkg)
	if err != nil {
		return err
	}
	if t.cc == nil {
		return fmt.Errorf("%s does not provide a C++ runtime", l)
	}
	tc.runtime = t.cc
	return nil
}

func (a *analyzer) resolveProto(l label, r *rule, srcs []string) (target, error) {
	tc, err := a.protoTools()
	if err != nil {
		return target{}, err
	}
	p := &protoInfo{owner: l}
	for i, text := range append(r.proto.deps, r.proto.exports...) {
		d, err := a.parseLabel(l.pkg, text)
		if err != nil {
			return target{}, err
		}
		t, err := a.resolve(d, l.pkg)
		if err != nil {
			return target{}, err
		}
		if t.proto == nil {
			return target{}, fmt.Errorf("expected a proto_library dependency, got %s", d)
		}
		// Exports are checked as proto labels but do not add import paths.
		if i < len(r.proto.deps) {
			p.deps = append(p.deps, t.proto)
		}
	}
	if r.kind == "cc_proto_library" {
		if len(p.deps) != 1 {
			return target{}, fmt.Errorf("cc_proto_library requires exactly one dependency")
		}
		if a.cpu() != "k8" {
			return target{}, fmt.Errorf("no C++ toolchain for CPU %s", a.cpu())
		}
		if err := tc.loadRuntime(a); err != nil {
			return target{}, err
		}
		return a.ccProto(p.deps[0])
	}
	if err := a.protoSources(p, r.proto, srcs); err != nil {
		return target{}, err
	}
	p.descriptor = a.binPrefix() + path.Join(l.pkg, l.name+"-descriptor-set.proto.bin")
	act := &action{Outputs: []string{p.descriptor}}
	var direct []string
	for _, dep := range p.deps {
		direct = append(direct, dep.direct...)
	}
	if len(srcs) == 0 {
		// An alias library forwards the import permissions of its deps.
		p.direct = unique(direct)
		act.Text = &textAction{}
	} else {
		p.direct = p.imports
		allowed := unique(append(direct, p.imports...))
		act.Args = []string{tc.protoc, "--direct_dependencies", strings.Join(allowed, ":"),
			"--direct_dependencies_violation_msg=%s is imported, but " + l.String() + " doesn't directly depend on a proto_library that 'srcs' it.",
			"--descriptor_set_out=" + p.descriptor}
		p.addSources(act, true)
	}
	a.producers[p.descriptor] = act
	return target{proto: p, files: act.Outputs}, nil
}

func (a *analyzer) protoSources(p *protoInfo, attrs *protoAttrs, srcs []string) error {
	bin := a.binPrefix()
	l := p.owner
	repo, pkg := splitRepository(l.pkg)
	root := ""
	if repo != "" {
		root = "external/" + repo
	}
	p.outRoot = path.Join(bin, root)
	strip := strings.TrimPrefix(attrs.strip, "/")
	if strip != "" && !validPath(strip) || attrs.prefix != "" && !validPath(attrs.prefix) {
		return fmt.Errorf("invalid proto import prefix")
	}
	if !strings.HasPrefix(attrs.strip, "/") {
		strip = path.Join(pkg, strip)
	}
	if strip != "" || attrs.prefix != "" {
		p.strip = path.Join("_virtual_imports", l.name)
		p.outRoot = path.Join(bin, l.pkg, p.strip)
	}
	base := path.Join(root, strip)
	if base != "" {
		base += "/"
	}
	for _, src := range srcs {
		rel, _ := relativeFile(src, bin)
		name, ok := strings.CutPrefix(rel, base)
		if !ok || (path.Ext(name) != ".proto" && path.Ext(name) != ".protodevel") {
			return fmt.Errorf("expected a proto source under %q, got %s", base, src)
		}
		if p.strip != "" {
			name = path.Join(attrs.prefix, name)
			link := path.Join(p.outRoot, name)
			a.producers[link] = &action{Inputs: []string{src}, Outputs: []string{link}, Link: fileLink}
			src = link
		}
		p.srcs = append(p.srcs, src)
		p.imports = append(p.imports, name)
	}
	return nil
}

// Map individual files rather than whole roots. Even in a shared execution
// tree protoc must only see the declared transitive import closure.
func (p *protoInfo) addSources(act *action, descriptors bool) {
	seen := make(map[*protoInfo]bool)
	var visit func(*protoInfo)
	visit = func(dep *protoInfo) {
		if seen[dep] {
			return
		}
		seen[dep] = true
		if descriptors && dep != p {
			act.Inputs = append(act.Inputs, dep.descriptor)
		}
		for i, src := range dep.srcs {
			act.Args = append(act.Args, "-I"+dep.imports[i]+"="+src)
			act.Inputs = append(act.Inputs, src)
		}
		for _, child := range dep.deps {
			visit(child)
		}
	}
	visit(p)
	act.Args = append(act.Args, p.srcs...)
}

func (a *analyzer) ccProto(p *protoInfo) (target, error) {
	if p.cpp != nil {
		return *p.cpp, nil
	}
	tc := a.protobuf
	deps := []*ccInfo{tc.runtime}
	for _, child := range p.deps {
		t, err := a.ccProto(child)
		if err != nil {
			return target{}, err
		}
		deps = append(deps, t.cc)
	}
	if len(p.srcs) == 0 || tc.excluded[p.owner] {
		p.cpp = &target{cc: &ccInfo{deps: deps}}
		return *p.cpp, nil
	}
	act := action{Args: []string{tc.protoc, "--cpp_out=" + p.outRoot}}
	p.addSources(&act, false)
	var srcs, hdrs []string
	for _, name := range p.imports {
		base := path.Join(p.outRoot, strings.TrimSuffix(name, path.Ext(name)))
		srcs = append(srcs, base+".pb.cc")
		hdrs = append(hdrs, base+".pb.h")
	}
	act.Outputs = append(hdrs, srcs...)
	a.materializeFiles(act.Inputs)
	a.graph.Actions = append(a.graph.Actions, act)
	r := &rule{kind: "cc_proto_library", cc: &ccAttrs{strip: p.strip}}
	t, err := a.compile(p.owner, r, srcs, hdrs, nil, nil, deps)
	if err != nil {
		return target{}, err
	}
	t.files = append(act.Outputs, t.files...)
	p.cpp = &t
	return t, nil
}

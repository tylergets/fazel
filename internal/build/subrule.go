package build

import (
	"fmt"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

// Definitions live in shared .bzl globals. The configured attributes and
// allowed calls belong to a single rule or aspect implementation thread.
type subrule struct {
	name, pkg string
	impl      starlark.Callable
	defaults  []pendingAttr
	tools     toolchainRequirements
	fragments ruleFragments
	subrules  subruleList
}

type subruleList []*subrule

func (list *subruleList) Unpack(v starlark.Value) error {
	items, ok := v.(*starlark.List)
	if !ok {
		return fmt.Errorf("expected a list of subrules")
	}
	for item := range items.Elements() {
		def, ok := item.(*subrule)
		if !ok {
			return fmt.Errorf("expected a subrule, got %s", item.Type())
		}
		*list = append(*list, def)
	}
	return nil
}

func (d *subrule) Name() string        { return d.name }
func (d *subrule) String() string      { return "<subrule " + d.name + ">" }
func (*subrule) Type() string          { return "Subrule" }
func (*subrule) Truth() starlark.Bool  { return true }
func (*subrule) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: Subrule") }
func (d *subrule) Freeze() {
	d.impl.Freeze()
	for _, attr := range d.defaults {
		attr.field.def.Freeze()
	}
}

func (p *loader) defineSubrule(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	d := &subrule{pkg: p.definingPackage(thread)}
	var attrs *starlark.Dict
	var fragments stringList
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "implementation", &d.impl, "attrs?", &attrs,
		"fragments?", &fragments, "toolchains?", &d.tools, "subrules?", &d.subrules); err != nil {
		return nil, err
	}
	var ok bool
	d.fragments, ok = parseFragments(fragments)
	if !ok {
		return nil, fmt.Errorf("unsupported subrule fragments %v", fragments)
	}
	if attrs != nil {
		fields, err := p.ruleFields(d.impl, attrs, execGroups{})
		if err != nil {
			return nil, err
		}
		for i := range fields {
			f := &fields[i]
			if !strings.HasPrefix(f.name, "_") || f.def == nil || f.compute != nil || f.cfg != nil || f.unsupported != "" ||
				(f.kind != "label" && f.kind != "files" && f.kind != "label_list" && f.kind != "executable") {
				return nil, fmt.Errorf("subrule %s: expected a private label or label_list with a default", f.name)
			}
			d.defaults = append(d.defaults, pendingAttr{field: f})
		}
	}
	return d, nil
}

type subruleScope struct {
	owner   *ruleContext
	allowed subruleList
	bound   map[*subrule]*ruleContext
	active  *subruleContext
}

func (list subruleList) configure(thread *starlark.Thread, owner *ruleContext) error {
	if len(list) == 0 {
		return nil
	}
	scope := &subruleScope{owner: owner, allowed: list, bound: make(map[*subrule]*ruleContext)}
	if err := scope.bind(thread, list); err != nil {
		return err
	}
	thread.SetLocal("subrules", scope)
	return nil
}

// Bazel lifts implicit dependencies to the owner even if its implementation
// never calls the subrule. Keep separate views so identical private names
// don't collide or leak into ctx.attr, and bind shared descendants only once.
func (s *subruleScope) bind(thread *starlark.Thread, list subruleList) error {
	actions := s.owner.actions
	for _, d := range list {
		if d.name == "" {
			return fmt.Errorf("subrule must be exported by a .bzl file")
		}
		if s.bound[d] != nil {
			continue
		}
		ctx := &ruleContext{actions: actions, fragments: d.fragments}
		params := &rule{name: actions.owner.name, custom: &customRule{
			defPkg: d.pkg, toolchains: d.tools, deferred: d.defaults,
			values: starlark.StringDict{}, inputs: map[string]inputAttr{},
		}}
		if _, err := actions.analyzer.configureContext(thread, actions.owner, params, ctx); err != nil {
			return fmt.Errorf("subrule %s: %w", d.name, err)
		}
		s.bound[d] = ctx
		if err := s.bind(thread, d.subrules); err != nil {
			return err
		}
	}
	return nil
}

func (d *subrule) CallInternal(thread *starlark.Thread, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	scope, _ := thread.Local("subrules").(*subruleScope)
	if scope == nil || !slices.Contains(scope.allowed, d) {
		return nil, fmt.Errorf("must declare %q in 'subrules'", d.name)
	}
	ctx := scope.bound[d]
	for _, attr := range d.defaults {
		f := attr.field
		key := starlark.String(f.name)
		for _, pair := range kwargs {
			if pair[0] == key {
				return nil, fmt.Errorf("%s is an implicit dependency and cannot be overridden", key)
			}
		}
		value, err := ctx.attr.Attr(f.name)
		if err != nil {
			return nil, err
		}
		switch f.kind {
		case "label": // allow_single_file
			value, err = ctx.file.Attr(f.name)
		case "executable":
			if value != starlark.None {
				value, err = value.(*dependency).Attr("files_to_run")
			}
		}
		if err != nil {
			return nil, err
		}
		kwargs = append(kwargs, starlark.Tuple{key, value})
	}
	call := &subruleContext{ctx, scope}
	allowed, parent := scope.allowed, scope.active
	scope.allowed, scope.active, scope.owner.locked = d.subrules, call, true
	defer func() {
		scope.allowed, scope.active, scope.owner.locked = allowed, parent, parent != nil
		call.ctx, call.scope = nil, nil
	}()
	return starlark.Call(thread, d.impl, append(starlark.Tuple{call}, args...), kwargs)
}

type subruleContext struct {
	ctx   *ruleContext
	scope *subruleScope
}

func (*subruleContext) Type() string          { return "subrule_ctx" }
func (*subruleContext) String() string        { return "<subrule_ctx>" }
func (*subruleContext) Freeze()               {}
func (*subruleContext) Truth() starlark.Bool  { return true }
func (*subruleContext) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: subrule_ctx") }
func (*subruleContext) AttrNames() []string {
	return []string{"actions", "fragments", "label", "toolchains"}
}
func (c *subruleContext) Attr(name string) (starlark.Value, error) {
	if c.ctx == nil || c.scope.active != c {
		return nil, fmt.Errorf("cannot access subrule_ctx outside its implementation")
	}
	if name == "toolchains" {
		auto, _ := c.scope.owner.attr.Attr("_use_auto_exec_groups")
		if auto != starlark.True {
			return nil, fmt.Errorf("subrules using toolchains must enable automatic exec-groups")
		}
	}
	if !slices.Contains(c.AttrNames(), name) {
		return nil, nil
	}
	return c.ctx.Attr(name)
}

// A subrule's execution group is inferred from its own toolchain declaration.
func checkSubruleAction(thread *starlark.Thread, kwargs []starlark.Tuple) error {
	scope, _ := thread.Local("subrules").(*subruleScope)
	if scope == nil || scope.active == nil {
		return nil
	}
	for _, pair := range kwargs {
		switch pair[0] {
		case starlark.String("exec_group"), starlark.String("toolchain"):
			return fmt.Errorf("%s may not be specified in subrules", pair[0])
		}
	}
	return nil
}

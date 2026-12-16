package build

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"fazel/internal/cache"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var actionsProvider = &provider{key: "Actions"}

// For ordinary rules keep only registration order and argument boundaries
// during analysis. The execution graph already owns the actual arguments.
// A negative boundary denotes the next deferred chunk (trees or param files).
type registeredAction struct {
	act    *action
	starts []int
}

func (d *dependency) targetActions() (starlark.Value, error) {
	l := d.label
	if d.actual != nil {
		l = *d.actual
	}
	p := d.cfg.files[l.pkg]
	if p == nil || p.rules[l.name] == nil {
		return nil, fmt.Errorf("unavailable actions for %s", l)
	}
	r := p.rules[l.name]
	s := ruleActions{owner: l, analyzer: d.cfg, inspection: new(actionInspection)}
	switch {
	case r.custom != nil:
		for _, reg := range r.custom.registered {
			s.inspectAction(reg)
		}
	case r.kind == "genrule":
		if err := s.inspectGenrule(d.files); err != nil {
			return nil, err
		}
	case r.kind == "filegroup":
	default:
		return nil, fmt.Errorf("unsupported action inspection for %s", r.kind)
	}
	list := starlark.NewList(s.inspection.views)
	list.Freeze()
	return list, nil
}

// Genrules run with the setup flags inlined by the executor. The Starlark
// view instead includes Bazel's implicit setup script and shell command.
func (s *ruleActions) inspectGenrule(files *fileSet) error {
	outputs := files.flatten()
	if len(outputs) == 0 {
		return fmt.Errorf("missing genrule outputs for %s", s.owner)
	}
	producer := s.analyzer.producers[outputs[0].(*ruleFile).name]
	if producer == nil || producer.Script != "" {
		return fmt.Errorf("unsupported genrule script inspection for %s", s.owner)
	}
	act := *producer
	act.mnemonic = "Genrule"
	act.Inputs = append(slices.Clone(act.Inputs), genruleSetup)
	act.Args = []string{s.inspectionShell(), "-c", "source " + genruleSetup + "; " + act.Command}
	act.Run = &runAction{DefaultEnv: true}
	s.inspectAction(registeredAction{act: &act})
	return nil
}

func (s *ruleActions) inspectionShell() string {
	if shell := s.analyzer.base.opts.ShellExecutable; shell != "" {
		return shell
	}
	if shell := os.Getenv("FAZEL_SCRIPT_SHELL"); shell != "" {
		return shell
	}
	return "/bin/bash"
}

// Only _skylark_testable rules retain analysis-time File and Args values.
// Inspection must not make an otherwise unused action reachable.
type actionInspection struct {
	files map[string]*ruleFile
	views []starlark.Value
}

type actionsInfo struct {
	*starlarkstruct.Struct
	actions *starlark.List
}

func (s *ruleActions) createdActions(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs); err != nil {
		return nil, err
	}
	if s.inspection == nil {
		return starlark.None, nil
	}
	return s.inspection.snapshot(), nil
}

// Each call returns the actions registered so far. All files of the same
// action point at one view, while Target.actions lists it just once.
func (i *actionInspection) snapshot() *actionsInfo {
	index := starlark.NewDict(len(i.views))
	for _, view := range i.views {
		for _, f := range view.(*actionView).outputs.direct {
			index.SetKey(f, view)
		}
	}
	index.Freeze()
	list := starlark.NewList(slices.Clone(i.views))
	list.Freeze()
	return &actionsInfo{starlarkstruct.FromStringDict(actionsProvider, starlark.StringDict{"by_file": index}), list}
}

type actionView struct {
	starlark.HasAttrs
	outputs  *fileSet
	template string
	text     *textAction
	analyzer *analyzer
	trees    bool
}

func (*actionView) Type() string { return "Action" }

func (v *actionView) Attr(name string) (starlark.Value, error) {
	if name == "argv" && v.trees {
		return nil, fmt.Errorf("cannot expand directory arguments during analysis")
	}
	if name != "content" || v.template == "" {
		return v.HasAttrs.Attr(name)
	}
	// Only inspecting expanded content makes the template bytes an
	// analysis input. A normal expand_template remains execution-only.
	if strings.HasPrefix(v.template, "bazel-out/") {
		return nil, fmt.Errorf("cannot read generated template %s during analysis", v.template)
	}
	g := &v.analyzer.graph
	data, err := g.Repositories.readFile(v.template)
	if err != nil {
		return nil, err
	}
	g.Modules[v.template] = cache.Digest(data)
	return starlark.String(v.text.expandTemplate(string(data))), nil
}

func (text *textAction) expandTemplate(content string) string {
	for _, pair := range text.Substitutions {
		content = strings.ReplaceAll(content, pair[0], pair[1])
	}
	return content
}

func (s *ruleActions) inspectAction(reg registeredAction) {
	act := reg.act
	i := s.inspection
	files := func(names []string, output bool) *fileSet {
		set := &fileSet{}
		for _, name := range names {
			f := s.outputs[name].file
			if f == nil {
				f = i.files[name]
			}
			if f == nil {
				rel, _ := relativeFile(name, "")
				f = &ruleFile{name: name, short: shortPath(rel)}
				if output {
					f.owner, f.directory, f.symlink = s.owner, act.isTree(name), act.LinkTarget != ""
				}
			}
			set.direct = append(set.direct, f)
		}
		return set
	}
	v := &actionView{outputs: files(act.Outputs, true)}
	fields := starlark.StringDict{
		"inputs": files(act.Inputs, false), "outputs": v.outputs, "env": emptyDict,
		"args": starlark.None, "argv": starlark.None, "content": starlark.None, "substitutions": starlark.None,
	}
	mnemonic := act.mnemonic
	switch {
	case act.Link != 0 || act.LinkTarget != "":
		mnemonic = "Symlink"
	case act.Text != nil && act.Text.Transform != nil:
		mnemonic = "TranslateBuildInfo"
	case act.Text != nil:
		mnemonic = "FileWrite"
		if len(act.Inputs) == 0 {
			fields["content"] = starlark.String(act.Text.Content)
		} else if act.Text.Args == nil {
			mnemonic = "TemplateExpand"
			v.template, v.text, v.analyzer = act.Inputs[0], act.Text, s.analyzer
			subs := starlark.NewDict(len(act.Text.Substitutions))
			for _, pair := range act.Text.Substitutions {
				subs.SetKey(starlark.String(pair[0]), starlark.String(pair[1]))
			}
			fields["substitutions"] = subs
		}
	default:
		if act.Run != nil {
			env := starlark.NewDict(len(act.Run.Env))
			if act.Run.DefaultEnv {
				env.SetKey(starlark.String("PATH"), starlark.String(repositoryToolPath(s.analyzer.graph.RepoEnv)))
			}
			for _, entry := range act.Run.Env {
				key, value, _ := strings.Cut(entry, "=")
				env.SetKey(starlark.String(key), starlark.String(value))
			}
			fields["env"] = env
		}
		v.inspectArgs(fields, reg)
	}
	fields["mnemonic"] = starlark.String(mnemonic)
	v.HasAttrs = record("Action", fields)
	v.Freeze()
	i.views = append(i.views, v)
}

// argv is the expanded command before parameter-file spilling. args keeps
// each original Args separate and groups consecutive string arguments.
func (v *actionView) inspectArgs(fields starlark.StringDict, reg registeredAction) {
	args := reg.act.Args
	chunks := make([]starlark.Value, 1+len(reg.starts))
	argv := make([]string, 0, len(args))
	offset, deferred := 0, 0
	for j := range chunks {
		if j > 0 && reg.starts[j-1] < 0 {
			chunk := reg.act.Run.Deferred[deferred]
			deferred++
			v.trees = v.trees || len(chunk.Expansions) != 0
			chunks[j] = &commandArgs{argChunk: chunk}
			argv = append(argv, chunk.Values...)
			continue
		}
		end := len(args)
		if j < len(reg.starts) {
			end = reg.starts[j]
			if end < 0 {
				end = reg.act.Run.Deferred[deferred].At
			}
		}
		chunks[j] = &commandArgs{argChunk: argChunk{Values: args[offset:end]}}
		argv = append(argv, args[offset:end]...)
		offset = end
	}
	fields["args"] = starlark.NewList(chunks)
	fields["argv"] = stringList(argv).list()
}

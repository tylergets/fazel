package build

import (
	"fmt"
	"slices"
	"strings"

	"fazel/internal/cache"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

var actionsProvider = &provider{key: "Actions"}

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

func (s *ruleActions) inspectAction(act *action, fixed int, arguments *starlark.List) {
	i := s.inspection
	files := func(names []string) *fileSet {
		set := &fileSet{}
		for _, name := range names {
			f := s.outputs[name].file
			if f == nil {
				f = i.files[name]
			}
			if f == nil {
				rel, _ := relativeFile(name, "")
				f = &ruleFile{name: name, short: shortPath(rel)}
			}
			set.direct = append(set.direct, f)
		}
		return set
	}
	v := &actionView{outputs: files(act.Outputs)}
	fields := starlark.StringDict{
		"inputs": files(act.Inputs), "outputs": v.outputs, "env": emptyDict,
		"args": starlark.None, "argv": starlark.None, "content": starlark.None, "substitutions": starlark.None,
	}
	mnemonic := act.mnemonic
	switch {
	case act.Link != 0 || act.LinkTarget != "":
		mnemonic = "Symlink"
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
			for _, entry := range act.Run.Env {
				key, value, _ := strings.Cut(entry, "=")
				env.SetKey(starlark.String(key), starlark.String(value))
			}
			fields["env"] = env
		}
		v.inspectArgs(fields, act.Args[:fixed], arguments)
	}
	fields["mnemonic"] = starlark.String(mnemonic)
	v.HasAttrs = record("Action", fields)
	v.Freeze()
	i.views = append(i.views, v)
}

// argv is the expanded command before parameter-file spilling. args keeps
// each original Args separate and groups consecutive string arguments.
func (v *actionView) inspectArgs(fields starlark.StringDict, fixed []string, arguments *starlark.List) {
	chunks := []starlark.Value{&commandArgs{argChunk: argChunk{Values: fixed}}}
	argv := slices.Clone(fixed)
	var stringsChunk *commandArgs
	if arguments != nil {
		for arg := range arguments.Elements() {
			if text, ok := starlark.AsString(arg); ok {
				if stringsChunk == nil {
					stringsChunk = new(commandArgs)
					chunks = append(chunks, stringsChunk)
				}
				stringsChunk.Values = append(stringsChunk.Values, text)
				argv = append(argv, text)
				continue
			}
			stringsChunk = nil
			chunk := arg.(*commandArgs).snapshot()
			v.trees = v.trees || len(chunk.Expansions) != 0
			chunks = append(chunks, &commandArgs{argChunk: chunk})
			argv = append(argv, chunk.Values...)
		}
	}
	fields["args"] = starlark.NewList(chunks)
	fields["argv"] = stringList(argv).list()
}

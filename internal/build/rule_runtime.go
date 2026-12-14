package build

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// Bazel only predeclares the legacy executable if the implementation
// accesses ctx.outputs.executable. Other rules can choose their own name.
type ruleOutputs struct {
	*starlarkstruct.Struct
	actions *ruleActions
	legacy  *ruleFile
}

func (o *ruleOutputs) Attr(name string) (starlark.Value, error) {
	if name != "executable" || o.actions == nil {
		return o.Struct.Attr(name)
	}
	if o.legacy == nil {
		file, err := o.actions.declare(o.actions.owner.name)
		if err != nil {
			return nil, err
		}
		o.legacy = file
	}
	return o.legacy, nil
}

func (o *ruleOutputs) AttrNames() []string {
	names := o.Struct.AttrNames()
	if o.actions != nil {
		names = append(names, "executable")
	}
	return names
}

func (o *ruleOutputs) checkExecutable(t *target) error {
	if o.actions == nil {
		if len(t.programs) != 0 {
			return fmt.Errorf("non-executable rule returned an executable")
		}
		return nil
	}
	if o.legacy != nil {
		if len(t.programs) != 0 && t.programs[0] != o.legacy.name {
			return fmt.Errorf("DefaultInfo.executable conflicts with ctx.outputs.executable")
		}
		t.programs = []string{o.legacy.name}
	}
	if len(t.programs) != 1 || o.actions.producers[t.programs[0]] == nil {
		return fmt.Errorf("executable rule must produce its own executable")
	}
	if t.defaults == nil && !slices.Contains(t.files, t.programs[0]) {
		t.files = append(t.files, t.programs[0])
	}
	return nil
}

type ruleRunfiles struct {
	*starlarkstruct.Struct
	files *fileSet
}

func makeRunfiles(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var files *starlark.List
	var transitive *fileSet
	if err := starlark.UnpackArgs("runfiles", args, kwargs, "files?", &files, "transitive_files??", &transitive); err != nil {
		return nil, err
	}
	set := new(fileSet)
	if files != nil {
		for item := range files.Elements() {
			if _, ok := item.(*ruleFile); !ok {
				return nil, fmt.Errorf("expected File in runfiles, got %s", item.Type())
			}
			set.direct = append(set.direct, item)
		}
	}
	if transitive != nil {
		set.transitive = []*fileSet{transitive}
	}
	return &ruleRunfiles{record("runfiles", starlark.StringDict{"files": set}), set}, nil
}

var locationPattern = regexp.MustCompile(`\$\((location|execpath|rootpath|rlocationpath)s? [^)]*\)`)

func (s *ruleActions) expandLocation(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var input string
	var targets *starlark.List
	if err := starlark.UnpackArgs("expand_location", args, kwargs, "input", &input, "targets?", &targets); err != nil {
		return nil, err
	}
	locations := make(map[label][]string)
	if targets != nil {
		for item := range targets.Elements() {
			dep, ok := item.(*dependency)
			if !ok {
				return nil, fmt.Errorf("expected Target in expand_location")
			}
			var files []string
			for _, file := range dep.files.flatten() {
				files = append(files, file.(*ruleFile).name)
			}
			locations[dep.label] = files
		}
	}
	// Only expand location expressions; ordinary shell dollars stay literal.
	var result strings.Builder
	for {
		match := locationPattern.FindStringIndex(input)
		if match == nil {
			result.WriteString(input)
			return starlark.String(result.String()), nil
		}
		result.WriteString(input[:match[0]])
		value, err := s.analyzer.expand(input[match[0]:match[1]], s.owner.pkg, s.analyzer.binPrefix(), nil, nil, locations)
		if err != nil {
			return nil, err
		}
		result.WriteString(value)
		input = input[match[1]:]
	}
}

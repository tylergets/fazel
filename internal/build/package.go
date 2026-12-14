package build

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"go.starlark.net/starlark"
)

type label struct{ pkg, name string }

func (l label) String() string { return "//" + l.pkg + ":" + l.name }

var simpleName = regexp.MustCompile(`^[a-zA-Z0-9_./+-]+$`)

func validPath(name string) bool {
	return fs.ValidPath(name) && name != "." && simpleName.MatchString(name)
}

func parseLabel(pkg, text string) (label, error) {
	name := strings.TrimPrefix(text, ":")
	if absolute, ok := strings.CutPrefix(text, "//"); ok {
		var explicit bool
		pkg, name, explicit = strings.Cut(absolute, ":")
		if !explicit {
			name = path.Base(pkg)
		}
	}
	if (pkg != "" && !validPath(pkg)) || !validPath(name) {
		return label{}, fmt.Errorf("invalid label %q", text)
	}
	return label{pkg, name}, nil
}

type rule struct {
	name, out, cmd string
	srcs           []label
	public         bool
}

type stringList []string

func (sl *stringList) Unpack(v starlark.Value) error {
	list, ok := v.(*starlark.List)
	if !ok {
		return fmt.Errorf("expected a list, got %s", v.Type())
	}
	for i := 0; i < list.Len(); i++ {
		s, ok := starlark.AsString(list.Index(i))
		if !ok {
			return fmt.Errorf("expected a string at index %d", i)
		}
		*sl = append(*sl, s)
	}
	return nil
}

func evaluate(pkg, filename string, data []byte) (map[string]*rule, error) {
	rules := make(map[string]*rule)
	declare := func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if len(args) != 0 {
			return nil, fmt.Errorf("%s requires named arguments", fn.Name())
		}
		var r rule
		var srcs, outs, visibility stringList
		var executable bool
		params := []any{"name", &r.name}
		if fn.Name() == "genrule" {
			params = append(params, "outs", &outs, "cmd", &r.cmd, "executable?", &executable)
		}
		params = append(params, "srcs?", &srcs, "visibility?", &visibility)
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
			return nil, err
		}
		if !validPath(r.name) || rules[r.name] != nil {
			return nil, fmt.Errorf("invalid or duplicate target %q", r.name)
		}
		rules[r.name] = &r
		if fn.Name() == "genrule" {
			if len(outs) != 1 || !validPath(outs[0]) || rules[outs[0]] != nil {
				return nil, fmt.Errorf("%s requires one unique output", r.name)
			}
			r.out = outs[0]
			rules[r.out] = &r
		}
		if len(visibility) > 0 {
			if len(visibility) != 1 || (visibility[0] != "//visibility:public" && visibility[0] != "//visibility:private") {
				return nil, fmt.Errorf("unsupported visibility: %v", visibility)
			}
			r.public = visibility[0] == "//visibility:public"
		}
		for _, text := range srcs {
			l, err := parseLabel(pkg, text)
			if err != nil {
				return nil, err
			}
			r.srcs = append(r.srcs, l)
		}
		return starlark.None, nil
	}
	env := starlark.StringDict{
		"filegroup": starlark.NewBuiltin("filegroup", declare),
		"genrule":   starlark.NewBuiltin("genrule", declare),
	}
	_, err := starlark.ExecFile(&starlark.Thread{Name: filename}, filename, data, env)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filename, err)
	}
	return rules, nil
}

func expand(cmd, output string, inputs []string) (string, error) {
	var result strings.Builder
	for {
		before, rest, found := strings.Cut(cmd, "$")
		result.WriteString(before)
		if !found {
			return result.String(), nil
		}
		switch {
		case strings.HasPrefix(rest, "$"):
			result.WriteByte('$')
			cmd = rest[1:]
		case strings.HasPrefix(rest, "@"):
			result.WriteString(output)
			cmd = rest[1:]
		case strings.HasPrefix(rest, "<") && len(inputs) == 1:
			result.WriteString(inputs[0])
			cmd = rest[1:]
		case strings.HasPrefix(rest, "(SRCS)"):
			result.WriteString(strings.Join(inputs, " "))
			cmd = rest[len("(SRCS)"):]
		default:
			return "", fmt.Errorf("unsupported or invalid expansion at $%s", rest)
		}
	}
}

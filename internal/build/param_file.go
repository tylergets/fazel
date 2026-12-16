package build

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.starlark.net/starlark"
)

type paramFile struct {
	Reference argFormat
	Always    bool
}

func (a *commandArgs) configureParamFile(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if a.frozen {
		return nil, fmt.Errorf("cannot modify frozen Args")
	}
	if fn.Name() == "use_param_file" {
		p := new(paramFile)
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "param_file_arg", &p.Reference, "use_always?", &p.Always); err != nil {
			return nil, err
		}
		a.Param = p
		return a, nil
	}
	if a.Format != "" {
		return nil, fmt.Errorf("set_param_file_format may only be called once")
	}
	var format string
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "format", &format); err != nil {
		return nil, err
	}
	switch format {
	case "shell", "multiline", "flag_per_line":
		a.Format = format
	default:
		return nil, fmt.Errorf("unknown parameter file format %q", format)
	}
	return a, nil
}

// flag_per_line treats one add call as a single argument, even if the
// command stays inline. Preserve the boundaries of subsequent expansions.
func (a *commandArgs) snapshot() argChunk {
	c := a.argChunk
	if c.Format != "flag_per_line" || len(a.groups) == 0 {
		return c
	}
	c.Expansions = slices.Clone(c.Expansions)
	c.Values = nil
	next, tree := 0, 0
	for _, span := range a.groups {
		for tree < len(c.Expansions) && c.Expansions[tree].At <= span[0] {
			c.Expansions[tree].At -= next - len(c.Values)
			tree++
		}
		c.Values = append(c.Values, a.Values[next:span[0]]...)
		c.Values = append(c.Values, flagLine(a.Values[span[0]:span[1]])...)
		next = span[1]
	}
	for i := tree; i < len(c.Expansions); i++ {
		c.Expansions[i].At -= next - len(c.Values)
	}
	c.Values = append(c.Values, a.Values[next:]...)
	return c
}

func flagLine(args []string) []string {
	if len(args) < 2 {
		return args
	}
	line := strings.Join(args[1:], " ")
	if args[0] != "" {
		line = args[0] + "=" + line
	}
	return []string{line}
}

func shellArgument(s string) string {
	if s == "" {
		return "''"
	}
	for i, ch := range s {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' ||
			strings.ContainsRune("@%-_+:,./", ch) || ch == '~' && i > 0 {
			continue
		}
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

func paramContent(args []string, format string) string {
	var content strings.Builder
	content.Grow(argvSize(args))
	for _, value := range args {
		if format == "" || format == "shell" {
			value = shellArgument(value)
		}
		content.WriteString(value)
		content.WriteByte('\n')
	}
	return content.String()
}

func argvSize(args []string) int {
	n := len(args)
	for _, s := range args {
		n += len(s)
	}
	return n
}

// Bazel reserves space for a parameter file reference per command line,
// including each contiguous run of literal arguments.
func paramLimit(chunks int) int { return 32768 - 512*chunks }

// Materialize private response files only on an action miss, once any
// generated input directories have been verified and staged.
func (e *executor) expandArgs(act *action, dir string) ([]string, error) {
	members := make(map[string][]string)
	var args []string
	next, size, suffix := 0, 0, 0
	for _, chunk := range act.Run.Deferred {
		if chunk.At < next || chunk.At > len(act.Args) {
			return nil, fmt.Errorf("invalid argument offset")
		}
		args = append(args, act.Args[next:chunk.At]...)
		size += argvSize(act.Args[next:chunk.At])
		next = chunk.At
		values, err := chunk.expand(dir, members)
		if err != nil {
			return nil, err
		}
		p := chunk.Param
		n := argvSize(values)
		if p == nil || !p.Always && size+n <= act.Run.ParamLimit {
			args = append(args, values...)
			size += n
			continue
		}
		name := fmt.Sprintf("%s-%d.params", act.Outputs[0], suffix)
		suffix++
		if e.files[name] != nil {
			return nil, fmt.Errorf("parameter file conflicts with %s", name)
		}
		ref := p.Reference[0] + name + p.Reference[1]
		args = append(args, ref)
		size += len(ref) + 1
		if chunk.Format == "flag_per_line" {
			var flags []string
			for _, value := range values {
				if strings.HasPrefix(value, "--") {
					flags = append(flags, value)
				} else {
					args = append(args, value)
					size += len(value) + 1
				}
			}
			values = flags
		}
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0444)
		if err != nil {
			return nil, err
		}
		_, err = file.WriteString(paramContent(values, chunk.Format))
		closeErr := file.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return append(args, act.Args[next:]...), nil
}

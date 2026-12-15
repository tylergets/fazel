package build

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

func (a *analyzer) expand(cmd, pkg string, outputs, inputs []string, locations map[label][]string, vars map[string]string) (string, error) {
	if !strings.Contains(cmd, "$") {
		return cmd, nil
	}
	ctx := makeContext{analyzer: a, pkg: pkg, binPrefix: a.binPrefix(), outputs: outputs, inputs: inputs, locations: locations, vars: vars}
	return ctx.expand(cmd, 0)
}

type makeContext struct {
	*analyzer
	pkg, binPrefix  string
	outputs, inputs []string
	locations       map[label][]string
	lookup          func(label) ([]string, bool)
	vars            map[string]string
	substitutions   map[string]string
	runfiles        bool
}

func (c *makeContext) expand(cmd string, depth int) (string, error) {
	if depth > 10 {
		return "", fmt.Errorf("recursive Make variable expansion in %q", cmd)
	}
	pkg, binPrefix := c.pkg, c.binPrefix
	outputs, inputs := c.outputs, c.inputs
	var result strings.Builder
	for {
		before, rest, found := strings.Cut(cmd, "$")
		result.WriteString(before)
		if !found {
			return result.String(), nil
		}
		if rest == "" {
			return "", fmt.Errorf("unescaped $")
		}
		token := rest[:1]
		cmd = rest[1:]
		if token == "(" {
			var closed bool
			token, cmd, closed = strings.Cut(cmd, ")")
			if !closed {
				return "", fmt.Errorf("unterminated expansion")
			}
		}
		// ctx.expand_make_variables takes explicit substitutions, including
		// the short forms $@ and $<, even without genrule inputs/outputs.
		if value, ok := c.substitutions[token]; ok && token != "$" {
			if strings.Contains(value, "$") {
				var err error
				value, err = c.expand(value, depth+1)
				if err != nil {
					return "", err
				}
			}
			result.WriteString(value)
			continue
		}
		switch token {
		case "$":
			result.WriteByte('$')
		case "@":
			if len(outputs) != 1 {
				return "", fmt.Errorf("$@ requires one output")
			}
			result.WriteString(outputs[0])
		case "<":
			if len(inputs) != 1 {
				return "", fmt.Errorf("$< requires one input")
			}
			result.WriteString(inputs[0])
		case "SRCS":
			result.WriteString(strings.Join(inputs, " "))
		case "OUTS":
			result.WriteString(strings.Join(outputs, " "))
		case "@D", "RULEDIR":
			dir := path.Join(binPrefix, pkg)
			if token == "@D" && len(outputs) == 1 {
				dir = path.Dir(outputs[0])
			}
			result.WriteString(dir)
		default:
			if value, ok := c.vars[token]; ok {
				// Bazel's cc_helper follows only whole-variable aliases.
				// Genrules recursively expand the entire value.
				alias := strings.HasPrefix(value, "$(") && strings.HasSuffix(value, ")")
				if value != token && (c.outputs != nil || alias) {
					if c.outputs == nil && depth >= 9 {
						return "", fmt.Errorf("recursive C++ variable expansion in %q", value)
					}
					var err error
					value, err = c.expand(value, depth+1)
					if err != nil {
						return "", err
					}
				}
				result.WriteString(value)
				continue
			}
			switch token {
			case "BINDIR", "GENDIR":
				result.WriteString(strings.TrimSuffix(binPrefix, "/"))
				continue
			case "COMPILATION_MODE":
				result.WriteString(c.opts.Mode)
				continue
			case "TARGET_CPU":
				result.WriteString(c.targetCPU())
				continue
			}
			kind, text, _ := strings.Cut(token, " ")
			singular := strings.TrimSuffix(kind, "s")
			if singular != "location" && singular != "execpath" && singular != "rootpath" && singular != "rlocationpath" {
				return "", fmt.Errorf("unsupported expansion %q", token)
			}
			dep, err := c.parseLabel(pkg, strings.TrimSpace(text))
			if err != nil {
				return "", err
			}
			files, ok := c.locations[dep]
			if c.lookup != nil {
				files, ok = c.lookup(dep)
			}
			if !ok {
				return "", fmt.Errorf("%s is not a declared input", dep)
			}
			if len(files) == 0 {
				return "", fmt.Errorf("%s expands to no files for %s", kind, dep)
			}
			if c.runfiles && singular == "location" {
				// Binary/test args are interpreted from the runfiles workspace.
				singular = "rootpath"
			}
			// Multiple configured edges can name the same file. Bazel
			// orders and deduplicates the rendered paths, not the labels.
			var one [1]string
			paths := append(one[:0], files...)
			for i, file := range paths {
				switch singular {
				case "rootpath":
					file, _ = relativeFile(file, binPrefix)
					if !strings.Contains(file, "/") {
						file = "./" + file
					}
				case "rlocationpath":
					file, _ = relativeFile(file, binPrefix)
					if rest, ok := strings.CutPrefix(file, "external/"); ok {
						file = rest
					} else {
						ws, err := c.graph.workspace()
						if err != nil {
							return "", err
						}
						file = path.Join(ws, file)
					}
				}
				paths[i] = file
			}
			if len(paths) > 1 {
				slices.Sort(paths)
				paths = slices.Compact(paths)
			}
			if singular == kind && len(paths) != 1 {
				return "", fmt.Errorf("%s requires one file for %s", kind, dep)
			}
			for i, file := range paths {
				if i > 0 {
					result.WriteByte(' ')
				}
				result.WriteString(shellArgument(file))
			}
		}
	}
}

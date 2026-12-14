package build

import (
	"fmt"
	"path"
	"strings"
)

func (a *analyzer) expand(cmd, pkg, binPrefix string, outputs, inputs []string, locations map[label][]string) (string, error) {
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
		case "BINDIR", "GENDIR":
			result.WriteString(strings.TrimSuffix(binPrefix, "/"))
		default:
			kind, text, _ := strings.Cut(token, " ")
			singular := strings.TrimSuffix(kind, "s")
			if singular != "location" && singular != "execpath" && singular != "rootpath" && singular != "rlocationpath" {
				return "", fmt.Errorf("unsupported expansion %q", token)
			}
			dep, err := a.parseLabel(pkg, strings.TrimSpace(text))
			if err != nil {
				return "", err
			}
			files, ok := locations[dep]
			if !ok {
				return "", fmt.Errorf("%s is not a declared input", dep)
			}
			if singular == kind && len(files) != 1 {
				return "", fmt.Errorf("%s requires one file for %s", kind, dep)
			}
			for i, file := range files {
				if i > 0 {
					result.WriteByte(' ')
				}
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
						ws, err := a.graph.workspace()
						if err != nil {
							return "", err
						}
						file = path.Join(ws, file)
					}
				}
				result.WriteString(file)
			}
		}
	}
}

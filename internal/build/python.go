package build

import (
	"fmt"
	"os"
	"path"
	"strings"
)

// Use Bazel 7's non-zip launcher with a local Python 3 interpreter. The
// launcher depends on the template and entry point name; it is the action
// invoking the launcher that depends on the contents of its runfiles.
func (a *analyzer) python(l label, main string, srcs, runtime []string) (target, error) {
	if main == "" {
		main = l.name + ".py"
	}
	entry, err := a.parseLabel(l.pkg, main)
	if err != nil {
		return target{}, err
	}
	rel := path.Join(entry.pkg, entry.name)
	var found bool
	for _, src := range srcs {
		if strings.TrimPrefix(src, a.opts.binPrefix()) == rel {
			found = true
			break
		}
	}
	if !found || !strings.HasSuffix(rel, ".py") {
		return target{}, fmt.Errorf("expected Python main %s in srcs", entry)
	}
	ws, err := a.graph.workspace()
	if err != nil {
		return target{}, err
	}
	const template = "external/bazel_tools/tools/python/python_bootstrap_template.txt"
	if a.pythonInterpreter == "" {
		r, err := a.resolver()
		if err != nil {
			return target{}, err
		}
		if _, err := r.resolve("", "bazel_tools"); err != nil {
			return target{}, err
		}
		a.graph.Sources = append(a.graph.Sources, template)
		a.graph.RepoEnv["FAZEL_PYTHON"] = environmentKey("FAZEL_PYTHON")
		a.pythonInterpreter = os.Getenv("FAZEL_PYTHON")
	}
	python := a.pythonInterpreter
	if !path.IsAbs(python) {
		return target{}, fmt.Errorf("FAZEL_PYTHON must name an absolute Python 3 interpreter")
	}
	out := []string{a.opts.binPrefix() + path.Join(l.pkg, l.name)}
	a.graph.Actions = append(a.graph.Actions, action{
		Inputs: []string{template}, Outputs: out,
		Text: &textAction{Substitutions: [][2]string{
			{"%shebang%", "#!" + python}, {"%python_binary%", python},
			{"%workspace_name%", ws}, {"%main%", path.Join(ws, shortPath(rel))},
			{"%imports%", ""}, {"%coverage_tool%", ""},
			{"%is_zipfile%", "False"}, {"%import_all%", "True"},
		}},
	})
	return target{files: out, programs: out, runfiles: unique(append(runtime, srcs...))}, nil
}

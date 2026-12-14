package build

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"fazel/internal/cache"
)

// Use Bazel's Linux fastbuild exec paths inside genrules. Neither the local
// output directory nor the absolute checkout path belongs in a graph.
const binPrefix = "bazel-out/k8-fastbuild/bin/"

type action struct {
	Inputs  []string
	Output  string
	Command string
}

type graph struct {
	Packages map[string]string // empty digest means a checked non-package directory
	Sources  []string
	Actions  []action // topological order
}

type packageFile struct {
	name, digest string
	data         []byte
	rules        map[string]*rule
}

type analyzer struct {
	files  map[string]*packageFile
	done   map[label][]string
	active map[label]bool
	graph  graph
}

func (a *analyzer) lookup(pkg string) (*packageFile, error) {
	if f := a.files[pkg]; f != nil {
		return f, nil
	}
	f := new(packageFile)
	for _, base := range []string{"BUILD.bazel", "BUILD"} {
		filename := path.Join(pkg, base)
		data, err := os.ReadFile(filename)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		f.name, f.data, f.digest = filename, data, cache.Digest(data)
		break
	}
	a.files[pkg] = f
	return f, nil
}

func (a *analyzer) matches(g graph) bool {
	for pkg, digest := range g.Packages {
		f, err := a.lookup(pkg)
		if err != nil || f.digest != digest {
			return false
		}
	}
	return true
}

func analyze(targets []string, store cache.Store, stats *Stats) (graph, error) {
	a := analyzer{
		files:  make(map[string]*packageFile),
		done:   make(map[label][]string),
		active: make(map[label]bool),
		graph:  graph{Packages: make(map[string]string)},
	}
	roots := make([]label, len(targets))
	keyParts := make([]string, 0, 2*len(targets))
	for i, target := range targets {
		l, err := parseLabel("", target)
		if err != nil {
			return graph{}, err
		}
		f, err := a.lookup(l.pkg)
		if err != nil {
			return graph{}, err
		}
		roots[i] = l
		keyParts = append(keyParts, l.String(), f.digest)
	}
	// A single lookup yields the full action graph. Validate the transitive
	// BUILD manifest against this worktree before trusting it.
	key := cache.Key("analysis", keyParts)
	if data, ok := store.Get(key); ok {
		var hit graph
		if json.Unmarshal(data, &hit) == nil && a.matches(hit) {
			stats.AnalysisHit = true
			return hit, nil
		}
	}
	for _, l := range roots {
		if _, err := a.resolve(l, l.pkg); err != nil {
			return graph{}, fmt.Errorf("%s: %w", l, err)
		}
	}
	for _, f := range a.files {
		if f.rules != nil {
			stats.BuildEvaluations++
		}
	}
	data, err := json.Marshal(a.graph)
	if err != nil {
		return graph{}, err
	}
	store.Put(key, data)
	return a.graph, nil
}

// A new BUILD below a package changes which files that package can own.
func (a *analyzer) checkBoundary(l label) error {
	for dir := path.Dir(l.name); dir != "."; dir = path.Dir(dir) {
		pkg := path.Join(l.pkg, dir)
		f, err := a.lookup(pkg)
		if err != nil {
			return err
		}
		if f.name != "" {
			return fmt.Errorf("%s crosses package boundary //%s", l, pkg)
		}
		a.graph.Packages[pkg] = ""
	}
	return nil
}

func (a *analyzer) resolve(l label, from string) ([]string, error) {
	f, err := a.lookup(l.pkg)
	if err != nil {
		return nil, err
	}
	if f.name == "" {
		return nil, fmt.Errorf("no BUILD file for %s", l)
	}
	if f.rules == nil {
		f.rules, err = evaluate(l.pkg, f.name, f.data)
		if err != nil {
			return nil, err
		}
		a.graph.Packages[l.pkg] = f.digest
	}
	r := f.rules[l.name]
	if from != l.pkg && (r == nil || !r.public) {
		return nil, fmt.Errorf("%s is not visible to //%s", l, from)
	}
	if r != nil {
		l.name = r.name // a generated-file label aliases its producing rule
	}
	if files, ok := a.done[l]; ok {
		return files, nil
	}
	if a.active[l] {
		return nil, fmt.Errorf("dependency cycle at %s", l)
	}
	a.active[l] = true
	defer delete(a.active, l)
	var files []string
	if r == nil {
		if err := a.checkBoundary(l); err != nil {
			return nil, err
		}
		src := path.Join(l.pkg, l.name)
		if strings.HasPrefix(src, binPrefix) {
			return nil, fmt.Errorf("reserved source path %s", src)
		}
		a.graph.Sources = append(a.graph.Sources, src)
		files = []string{src}
	} else {
		seen := make(map[string]bool)
		for _, dep := range r.srcs {
			inputs, err := a.resolve(dep, l.pkg)
			if err != nil {
				return nil, err
			}
			for _, input := range inputs {
				if !seen[input] {
					files = append(files, input)
					seen[input] = true
				}
			}
		}
		if r.out != "" {
			if err := a.checkBoundary(label{l.pkg, r.out}); err != nil {
				return nil, err
			}
			out := binPrefix + path.Join(l.pkg, r.out)
			cmd, err := expand(r.cmd, out, files)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", l, err)
			}
			a.graph.Actions = append(a.graph.Actions, action{Inputs: files, Output: out, Command: cmd})
			files = []string{out}
		}
	}
	a.done[l] = files
	return files, nil
}

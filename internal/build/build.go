// Package build evaluates one request. All reusable state lives in the cache.
package build

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"fazel/internal/cache"
)

type Stats struct {
	AnalysisHit      bool `json:"analysis_hit"`
	BuildEvaluations int  `json:"build_evaluations"`
	ExecutedActions  int  `json:"executed_actions"`
	ActionHits       int  `json:"action_hits"`
}

type artifact struct {
	ready  chan struct{}
	data   []byte
	mode   os.FileMode
	digest string
	hit    bool
	err    error
}

// Run builds targets relative to the workspace root (the working directory).
func Run(targets []string, store cache.Store) (Stats, error) {
	var stats Stats
	g, err := analyze(targets, store, &stats)
	if err != nil {
		return stats, err
	}
	files := make(map[string]*artifact)
	for _, name := range g.Sources {
		info, err := os.Stat(name)
		if err != nil {
			return stats, err
		}
		if !info.Mode().IsRegular() {
			return stats, fmt.Errorf("%s is not a regular file", name)
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return stats, err
		}
		files[name] = &artifact{data: data, digest: cache.Digest(data), mode: 0444 | info.Mode()&0111}
	}
	for _, a := range g.Actions {
		files[a.Output] = &artifact{ready: make(chan struct{}), mode: 0555}
	}
	// Wait for prerequisites before taking a worker slot. A diamond's shared
	// prerequisite runs once and closing its channel wakes both dependents.
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for _, a := range g.Actions {
		wg.Go(func() {
			out := files[a.Output]
			defer close(out.ready)
			for _, name := range a.Inputs {
				if in := files[name]; in.ready != nil {
					<-in.ready
					if in.err != nil {
						out.err = in.err
						return
					}
				}
			}
			slots <- struct{}{}
			defer func() { <-slots }()
			out.data, out.hit, out.err = a.execute(files, store)
			if out.err == nil {
				out.digest = cache.Digest(out.data)
				name := filepath.Join("fazel-bin", strings.TrimPrefix(a.Output, binPrefix))
				out.err = cache.WriteFile(name, out.data, out.mode)
			}
		})
	}
	wg.Wait()
	for _, a := range g.Actions {
		out := files[a.Output]
		if out.err != nil {
			return stats, fmt.Errorf("%s: %w", a.Output, out.err)
		}
		if out.hit {
			stats.ActionHits++
		} else {
			stats.ExecutedActions++
		}
	}
	return stats, nil
}

func (a action) execute(files map[string]*artifact, store cache.Store) ([]byte, bool, error) {
	// The Nix shell supplies an immutable, ordered set of tools. An ambient
	// PATH can change in place, so never reuse action outputs in that case.
	tools := os.Getenv("FAZEL_TOOL_PATH")
	var key string
	shell := "bash"
	if tools != "" {
		shell = filepath.Join(filepath.SplitList(tools)[0], "bash")
		parts := []any{runtime.GOOS, runtime.GOARCH, tools, a}
		for _, name := range a.Inputs {
			parts = append(parts, files[name].digest, files[name].mode)
		}
		key = cache.Key("action", parts)
		if data, ok := store.Get(key); ok {
			return data, true, nil
		}
	} else {
		tools = os.Getenv("PATH")
	}
	dir, err := os.MkdirTemp("", "fazel-action-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	for _, name := range a.Inputs {
		in := files[name]
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return nil, false, err
		}
		if err := os.WriteFile(p, in.data, in.mode); err != nil {
			return nil, false, err
		}
	}
	out := filepath.Join(dir, a.Output)
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return nil, false, err
	}
	cmd := exec.Command(shell, "-e", "-o", "pipefail", "-c", a.Command)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + tools, "LC_ALL=C"}
	if log, err := cmd.CombinedOutput(); err != nil {
		return nil, false, fmt.Errorf("%w: %s", err, log)
	}
	info, err := os.Lstat(out)
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("expected regular output file")
	}
	data, err := os.ReadFile(out)
	if err == nil && key != "" {
		store.Put(key, data)
	}
	return data, false, err
}

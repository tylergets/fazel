// Package build evaluates one request. All reusable state lives in the cache.
package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fazel/internal/cache"
)

type Options struct {
	Cxxopts                          []string
	features                         featureRequests
	Command, Strategy, Cleanup, Mode string
	ShellExecutable                  string
	DisableDownloads                 bool
	Jobs                             int
	Args                             []string
	Progress                         Progress
}

// Progress is request-local. Parallel workers can report overlapping activities.
type Progress interface {
	Phase(name string, total int)
	Activity(label string) func()
	Download(name string, transfer *Transfer) func(error)
	Advance()
	Started(output string)
	Completed(output, status string)
	Running(program string)
	Flush()
}

type Stats struct {
	AnalysisHit      bool  `json:"analysis_hit"`
	BuildEvaluations int   `json:"build_evaluations"`
	ExecutedActions  int   `json:"executed_actions"`
	ActionHits       int   `json:"action_hits"`
	AnalysisUS       int64 `json:"analysis_us"`
	InputsUS         int64 `json:"inputs_us"`
	ExecutionUS      int64 `json:"execution_us"`
	StagedInputs     int64 `json:"staged_inputs"`
}

type artifact struct {
	data       []byte
	restoreKey string // tree cache record or verified regular-file identity
	mode       os.FileMode
	digest     string
	producer   *task
	stage      sync.Once
	stageErr   error
}

type task struct {
	a        *action
	pending  atomic.Int32
	children []*task
	hit      bool
}

type executor struct {
	repos       repositories
	repoLinks   map[string]string
	store       cache.Store
	outputMemo  cache.OutputMemo
	progress    Progress
	messages    map[string]string
	files       map[string]*artifact
	local       bool
	binPrefix   string
	tools       sync.Map // action tool name -> resolved executable
	pathEnv     string
	platform    string
	shell       string
	shellKey    string
	ccPlatforms map[string]string
	existing    bool
	openRoot    func() (string, error)
	staged      atomic.Int64
}

// Run builds targets relative to the current workspace.
func Run(targets []string, store cache.Store, opts Options) (Stats, error) {
	var stats Stats
	if opts.Strategy != "local" && opts.Strategy != "isolated" {
		return stats, fmt.Errorf("unsupported spawn strategy %q", opts.Strategy)
	}
	if opts.Cleanup != "immediate" && opts.Cleanup != "deferred" {
		return stats, fmt.Errorf("unsupported cleanup policy %q", opts.Cleanup)
	}
	if opts.Jobs < 1 || opts.Jobs > 4096 {
		return stats, fmt.Errorf("jobs must be between 1 and 4096")
	}
	if opts.ShellExecutable != "" && !filepath.IsAbs(opts.ShellExecutable) {
		return stats, fmt.Errorf("--shell_executable requires an absolute path")
	}
	switch opts.Mode {
	case "fastbuild", "dbg", "opt":
	default:
		return stats, fmt.Errorf("unsupported compilation mode %q", opts.Mode)
	}
	start := time.Now()
	g, err := analyze(targets, store, &stats, opts)
	if err != nil {
		return stats, starlarkLocation(err)
	}
	stats.AnalysisUS = time.Since(start).Microseconds()
	if opts.Progress != nil {
		opts.Progress.Phase("Reading inputs", len(g.Sources))
	}
	start = time.Now()
	e := executor{store: store, local: opts.Strategy == "local", binPrefix: opts.binPrefix(), files: make(map[string]*artifact, len(g.Sources)+len(g.Actions))}
	if g.TargetPrefix != "" {
		if !validBin(e.outputPath(g.TargetPrefix)) {
			return stats, fmt.Errorf("invalid target configuration %q", g.TargetPrefix)
		}
		e.binPrefix = g.TargetPrefix
	}
	if err := e.prepareExecution(&g, opts); err != nil {
		return stats, err
	}
	if err := adoptBin(); err != nil {
		return stats, err
	}
	e.repos = g.Repositories
	e.repoLinks = g.RepoLinks
	if len(e.repoLinks) != 0 {
		if err := e.prepareRepoLinks(); err != nil {
			return stats, err
		}
	}
	e.progress, e.messages = opts.Progress, g.Messages
	if g.WorkspaceStatus {
		if err := e.workspaceStatus(); err != nil {
			return stats, err
		}
	}
	// Don't allocate an execution tree at all for a fully warm build.
	var lease *os.File
	e.openRoot = sync.OnceValues(func() (string, error) {
		f, err := store.ExecRoot()
		if err != nil {
			return "", err
		}
		lease = f
		return e.executionDir(f.Name())
	})
	defer func() {
		if lease != nil {
			if opts.Cleanup == "immediate" {
				_ = os.RemoveAll(lease.Name())
			}
			lease.Close()
		}
	}()
	if err := e.readSources(g.Sources, opts.Jobs, opts.Progress); err != nil {
		return stats, err
	}
	stats.InputsUS = time.Since(start).Microseconds()
	if opts.Progress != nil {
		opts.Progress.Phase("Building", len(g.Actions))
	}
	start = time.Now()
	if err := e.schedule(g.Actions, opts.Jobs, &stats); err != nil {
		return stats, starlarkLocation(err)
	}
	e.outputMemo.Save(store.Dir)
	for dest, src := range g.Mirrors {
		in := e.files[src]
		rel, ok := relativeFile(dest, e.binPrefix)
		if in == nil || in.producer == nil || e.files[dest] != nil || !ok || !filepath.IsLocal(rel) {
			return stats, fmt.Errorf("invalid output mirror %s from %s", dest, src)
		}
		if err := cache.PublishFile(e.outputPath(src), e.outputPath(dest), in.mode); err != nil {
			return stats, err
		}
	}
	// Never publish through the convenience link: a concurrent build can
	// select a different mode while we are restoring or staging outputs.
	bin := e.outputPath(e.binPrefix)
	if err := os.MkdirAll(bin, 0755); err != nil {
		return stats, err
	}
	if err := publishSymlink(bin, "fazel-bin"); err != nil {
		return stats, err
	}
	stats.ExecutionUS = time.Since(start).Microseconds()
	stats.StagedInputs = e.staged.Load()
	if opts.Command != "build" {
		if len(g.Programs) == 0 {
			return stats, fmt.Errorf("no runnable targets for %s", opts.Command)
		}
		return stats, g.runPrograms(&e, opts)
	}
	return stats, nil
}

func (e *executor) outputPath(name string) string {
	return filepath.Join("fazel-out", strings.TrimPrefix(name, "bazel-out/"))
}

func (e *executor) displayPath(name string) string {
	if rel, ok := strings.CutPrefix(name, e.binPrefix); ok {
		return filepath.Join("fazel-bin", rel)
	}
	return e.outputPath(name)
}

// Build edges in topological order. Only runnable actions occupy worker
// slots, so a six-figure graph doesn't require six figures of goroutines.
func (e *executor) schedule(actions []action, jobs int, stats *Stats) error {
	progress := e.progress
	if len(actions) == 0 {
		return nil
	}
	tasks := make([]task, len(actions))
	ready := make(chan *task, len(actions))
	var compiles []compileTask
	hasTrees := false
	var toolTrees map[string]*runAction
	// Resolve the generated header producers once per shared include set.
	// Source headers have already been read and require no scheduler edges.
	var headerDeps map[*compileHeaders][]*task
	for i := range actions {
		t := &tasks[i]
		t.a = &actions[i]
		if t.a.NoSandbox && t.a.Run != nil {
			for program := range t.a.Run.Runfiles {
				if in := e.files[program]; in != nil && in.producer != nil {
					if toolTrees == nil {
						toolTrees = make(map[string]*runAction)
					}
					toolTrees[program+".runfiles"] = t.a.Run
				}
			}
		}
		hasTrees = hasTrees || t.a.Directory || len(t.a.Trees) != 0 || t.a.LinkTarget != ""
		for _, name := range t.a.Inputs {
			in := e.files[name]
			if in == nil {
				return fmt.Errorf("unknown input %s", name)
			}
			if p := in.producer; p != nil {
				p.children = append(p.children, t)
				t.pending.Add(1)
			}
		}
		if h := t.a.headers; h != nil {
			deps, seen := headerDeps[h]
			if !seen {
				if headerDeps == nil {
					headerDeps = make(map[*compileHeaders][]*task)
				}
				for _, name := range h.names {
					in := e.files[name]
					if in == nil {
						return fmt.Errorf("unknown input %s", name)
					}
					if in.producer != nil {
						deps = append(deps, in.producer)
					}
				}
				headerDeps[h] = deps
			}
			for _, p := range deps {
				p.children = append(p.children, t)
				t.pending.Add(1)
			}
		}
		for _, name := range t.a.Outputs {
			rel, ok := relativeFile(name, e.binPrefix)
			if e.files[name] != nil || !ok || !filepath.IsLocal(rel) {
				return fmt.Errorf("invalid or conflicting output %s", name)
			}
			e.files[name] = &artifact{producer: t, mode: 0555}
		}
		if t.pending.Load() == 0 {
			if t.a.Depfile != "" && jobs > 1 && jobs < len(actions) {
				compiles = append(compiles, compileTask{t, e.compileWeight(t.a)})
				continue
			}
			ready <- t
		}
	}
	if hasTrees || len(toolTrees) != 0 {
		// A tree or unresolved link owns its entire subtree. Check after
		// indexing all outputs so the result is independent of task order.
		for i := range actions {
			for _, name := range actions[i].Outputs {
				if toolTrees[name] != nil {
					return fmt.Errorf("output %s conflicts with tool runfiles", name)
				}
				for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
					if toolTrees[parent] != nil {
						return fmt.Errorf("output %s nested under tool runfiles %s", name, parent)
					}
					if in := e.files[parent]; in != nil && in.producer != nil {
						return fmt.Errorf("output %s nested under output %s", name, parent)
					}
				}
			}
		}
	}
	sortCompiles(compiles, jobs)
	var nextCompile atomic.Int64
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var remaining atomic.Int64
	remaining.Store(int64(len(tasks)))
	// Split spare staging slots across all potentially concurrent actions.
	stageJobs := min(8, jobs/len(actions))
	var workers sync.WaitGroup
	for range min(jobs, len(tasks)) {
		workers.Go(func() {
			// A generator can release costly compiles while independent
			// objects are queued. Leave the smaller objects to fill gaps.
			more := len(compiles) != 0
			for {
				var t *task
				if more {
					select {
					case <-ctx.Done():
						return
					case t = <-ready:
					default:
						i := int(nextCompile.Add(1) - 1)
						if i < len(compiles) {
							t = compiles[i].task
						} else {
							more = false
						}
					}
				}
				if !more {
					select {
					case <-ctx.Done():
						return
					case t = <-ready:
					}
				}
				if t == nil {
					return
				}
				// A final link can have hundreds of restored objects. Once
				// the other actions finish, reuse idle slots to verify and
				// stage those files without exceeding the job limit.
				slots := stageJobs
				if len(t.a.Inputs) >= 128 && remaining.Load() == 1 {
					slots = min(8, jobs)
				}
				var output string
				if progress != nil {
					output = e.displayPath(t.a.Outputs[0])
					progress.Started(output)
				}
				hit, err := e.execute(ctx, t.a, slots)
				if err != nil {
					cancel(fmt.Errorf("%s: %w", t.a.Outputs[0], err))
					return
				}
				t.hit = hit
				if progress != nil {
					status := "Built"
					if hit {
						status = "Cached"
					}
					progress.Completed(output, status)
				}
				if remaining.Add(-1) == 0 {
					close(ready)
					return
				}
				for _, child := range t.children {
					if child.pending.Add(-1) == 0 {
						ready <- child
					}
				}
			}
		})
	}
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	for tree, run := range toolTrees {
		program := strings.TrimSuffix(tree, ".runfiles")
		if err := e.publishRunfiles(program, run.Workspace, run.Runfiles[program]); err != nil {
			return fmt.Errorf("%s: %w", tree, err)
		}
	}
	for i := range tasks {
		if tasks[i].hit {
			stats.ActionHits++
		} else {
			stats.ExecutedActions++
		}
	}
	return nil
}

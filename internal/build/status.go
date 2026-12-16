package build

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

const (
	stableStatus   = "bazel-out/stable-status.txt"
	volatileStatus = "bazel-out/volatile-status.txt"
)

func isStatusFile(name string) bool {
	return name == stableStatus || name == volatileStatus
}

// bazel_tools declares both stamped and redacted output groups. Register
// the translations lazily so selecting redacted headers needs no status.
func (s *ruleActions) transformStatus(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var transform *starlark.Function
	var template *ruleFile
	var name string
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "transform_func", &transform, "template", &template, "output_file_name", &name); err != nil {
		return nil, err
	}
	if !s.available(template) || template.directory {
		return nil, fmt.Errorf("%s: expected a template file", fn.Name())
	}
	callback, err := s.analyzer.deferFunction(transform)
	if err != nil {
		return nil, err
	}
	out, err := s.declare(name, "declare_file")
	if err != nil {
		return nil, err
	}
	status := stableStatus
	if fn.Name() == "transform_version_file" {
		status = volatileStatus
	}
	act := &action{Inputs: []string{status, template.name}, Text: &textAction{Transform: callback}, NoCache: status == volatileStatus}
	return out, s.register(act, starlark.Tuple{out}, "")
}

func (transform deferredFunction) translateStatus(data []byte, template string) (string, error) {
	thread := &starlark.Thread{Name: "TranslateBuildInfo"}
	fn, err := transform.function(thread)
	if err != nil {
		return "", err
	}
	status := starlark.NewDict(3)
	for line := range strings.SplitSeq(string(data), "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			status.SetKey(starlark.String(key), starlark.String(value))
		}
	}
	status.Freeze()
	result, err := starlark.Call(thread, fn, starlark.Tuple{status}, nil)
	if err != nil {
		return "", err
	}
	subs, ok := result.(*starlark.Dict)
	if !ok {
		return "", fmt.Errorf("%s: expected a dictionary of substitutions, got %s", fn.Name(), result.Type())
	}
	for _, pair := range subs.Items() {
		key, keyOK := starlark.AsString(pair[0])
		value, valueOK := starlark.AsString(pair[1])
		if !keyOK || !valueOK {
			return "", fmt.Errorf("%s: expected string substitutions", fn.Name())
		}
		template = strings.ReplaceAll(template, key, value)
	}
	return template, nil
}

// Only materialize status when a selected action or runfile actually needs
// it. bazel_lib also looks up both paths for ordinary Make substitutions.
func (e *executor) workspaceStatus() error {
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	username := os.Getenv("USER")
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	now := time.Now()
	if epoch, err := strconv.ParseInt(os.Getenv("SOURCE_DATE_EPOCH"), 10, 64); err == nil {
		now = time.Unix(epoch, 0)
	}
	stable := fmt.Appendf(nil, "BUILD_EMBED_LABEL \nBUILD_HOST %s\nBUILD_USER %s\n", host, username)
	volatile := fmt.Appendf(nil, "BUILD_TIMESTAMP %d\nFORMATTED_DATE %s\n", now.Unix(), now.UTC().Format("2006 Jan 02 15 04 05 Mon"))
	// Bazel stages the current timestamp on a miss but a change to volatile
	// status alone must not invalidate a cached action.
	e.files[stableStatus] = &artifact{mode: 0444, data: stable, digest: cache.Digest(stable)}
	e.files[volatileStatus] = &artifact{mode: 0444, data: volatile, digest: cache.Digest(nil)}
	if err := cache.WriteFile(e.outputPath(stableStatus), stable, 0444); err != nil {
		return err
	}
	return cache.WriteFile(e.outputPath(volatileStatus), volatile, 0444)
}

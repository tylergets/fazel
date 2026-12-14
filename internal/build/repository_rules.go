package build

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path"
	"runtime"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

type builtinFunc = func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error)

func (r *resolver) register(prefix, name string, repo *repository) (starlark.Value, error) {
	if !validRepo(name) || r.a.graph.Repositories[prefix+name] != nil {
		return nil, fmt.Errorf("invalid or duplicate generated repository @%s", name)
	}
	r.a.graph.Repositories[prefix+name] = repo
	return starlark.None, nil
}

// Resolve the default http_file target from an offline distdir. The input
// phase verifies the declared digest on every build, including graph hits.
func (r *resolver) httpFile(prefix string) builtinFunc {
	return func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name, digest, single string
		var urls stringList
		if err := starlark.UnpackArgs("http_file", args, kwargs, "name", &name, "urls?", &urls, "url?", &single, "sha256", &digest); err != nil {
			return nil, err
		}
		if single != "" {
			urls = append([]string{single}, urls...)
		}
		if data, err := hex.DecodeString(digest); err != nil || len(data) != 32 || len(urls) == 0 {
			return nil, fmt.Errorf("@%s requires a URL and SHA-256", name)
		}
		u, err := url.Parse(urls[0])
		if err != nil || !validPath(path.Base(u.Path)) {
			return nil, fmt.Errorf("invalid http_file URL %q", urls[0])
		}
		return r.register(prefix, name, &repository{
			Download: path.Base(u.Path), SHA256: digest,
			Build: map[string]string{"file/BUILD": `filegroup(name="file", srcs=["downloaded"], visibility=["//visibility:public"])`},
		})
	}
}

func environmentKey(name string) string {
	value, present := os.LookupEnv(name)
	return cache.Key("repository-env", []any{present, value})
}

// Configuration repositories can generate BUILD files without creating a
// workspace-side external/ tree or writing to a shared mutable directory.
func (r *resolver) repositoryRule(prefix string) builtinFunc {
	return func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var impl starlark.Callable
		var environ stringList
		var local bool
		if err := starlark.UnpackArgs("repository_rule", args, kwargs, "implementation", &impl, "environ?", &environ, "local?", &local); err != nil {
			return nil, err
		}
		return starlark.NewBuiltin(impl.Name(), func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var name string
			if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "name", &name); err != nil {
				return nil, err
			}
			env := starlark.NewDict(len(environ))
			for _, key := range environ {
				r.a.graph.RepoEnv[key] = environmentKey(key)
				if value, ok := os.LookupEnv(key); ok {
					if err := env.SetKey(starlark.String(key), starlark.String(value)); err != nil {
						return nil, err
					}
				}
			}
			env.Freeze()
			repo := &repository{Build: map[string]string{}}
			file := starlark.NewBuiltin("file", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
				var filename, content string
				if err := starlark.UnpackArgs("file", args, kwargs, "path", &filename, "content", &content); err != nil {
					return nil, err
				}
				if !validPath(filename) || (path.Base(filename) != "BUILD" && path.Base(filename) != "BUILD.bazel") {
					return nil, fmt.Errorf("repository_ctx.file only supports BUILD files: %q", filename)
				}
				repo.Build[filename] = content
				return starlark.None, nil
			})
			ctx := record("repository_ctx", starlark.StringDict{
				"file": file, "os": record("os", starlark.StringDict{"name": starlark.String(runtime.GOOS), "environ": env}),
			})
			if _, err := starlark.Call(thread, impl, starlark.Tuple{ctx}, nil); err != nil {
				return nil, err
			}
			return r.register(prefix, name, repo)
		}), nil
	}
}

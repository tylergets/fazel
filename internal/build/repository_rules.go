package build

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path"

	"fazel/internal/cache"
	"go.starlark.net/starlark"
)

type builtinFunc = func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error)

func (r *resolver) register(prefix, name string, repo *repository) (starlark.Value, error) {
	if !validRepo(name) || r.a.graph.Repositories[prefix+name] != nil || r.pending[prefix+name] != nil {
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
		filename := "downloaded"
		var executable bool
		var urls stringList
		if err := starlark.UnpackArgs("http_file", args, kwargs, "name", &name, "urls?", &urls, "url?", &single, "sha256", &digest,
			"downloaded_file_path?", &filename, "executable?", &executable); err != nil {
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
		if !validPath(filename) || filename == "BUILD" || filename == "BUILD.bazel" {
			return nil, fmt.Errorf("invalid downloaded_file_path %q", filename)
		}
		build := fmt.Sprintf(`package(default_visibility=["//visibility:public"])
exports_files([%q])
filegroup(name="file", srcs=[%q])`, filename, filename)
		npm := npmURL(urls[0])
		if executable || filename != "downloaded" || npm != "" {
			// Keep unselected platforms lazy and never chmod the distdir.
			file := repoFile{Download: &downloadedFile{File: path.Base(u.Path), SHA256: digest, NPM: npm}}
			if executable {
				file.Exec = 0111
			}
			return r.register(prefix, name, &repository{Generated: map[string]repoFile{
				"file/BUILD":       {Data: []byte(build)},
				"file/" + filename: file,
			}})
		}
		return r.register(prefix, name, &repository{
			Download: path.Base(u.Path), SHA256: digest,
			Build: map[string]string{"file/BUILD": build},
		})
	}
}

func environmentKey(name string) string {
	value, present := os.LookupEnv(name)
	return cache.Key("repository-env", []any{present, value})
}

// Record repository calls while the extension runs. Only invoke a repository
// implementation when a target actually needs that import.
func (r *resolver) repositoryRule(prefix string, p *loader) builtinFunc {
	return func(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var impl starlark.Callable
		var doc string
		var environ stringList
		var local, configure bool
		schema := starlark.NewDict(0)
		pkg, _ := thread.Local("package").(string)
		if err := starlark.UnpackArgs("repository_rule", args, kwargs, "implementation", &impl, "environ?", &environ, "local?", &local, "configure?", &configure, "attrs?", &schema, "doc?", &doc); err != nil {
			return nil, err
		}
		return starlark.NewBuiltin(impl.Name(), func(caller *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if r == nil {
				return nil, fmt.Errorf("repository rule %s cannot be called from a BUILD file", fn.Name())
			}
			from, _ := caller.Local("package").(string)
			values, err := r.repoAttributes(from, fn.Name(), schema, args, kwargs, true)
			if err != nil {
				return nil, err
			}
			name, _ := starlark.AsString(values["name"])
			full := prefix + name
			if !validRepo(name) || r.a.graph.Repositories[full] != nil || r.pending[full] != nil {
				return nil, fmt.Errorf("invalid or duplicate generated repository @%s", name)
			}
			values["name"] = starlark.String(full)
			values.Freeze()
			if r.pending == nil {
				r.pending = map[string]func() error{}
			}
			r.pending[full] = func() error {
				thread := p.thread(full, pkg)
				work := repoWork{resolver: r, environ: environ}
				thread.SetLocal("repository", &work)
				defer work.close()
				fields := starlark.StringDict{
					"attr": record("attr", values), "name": values["name"],
					"file":                 starlark.NewBuiltin("file", work.file),
					"template":             starlark.NewBuiltin("template", work.template),
					"delete":               starlark.NewBuiltin("delete", work.delete),
					"download":             starlark.NewBuiltin("download", work.download),
					"download_and_extract": starlark.NewBuiltin("download_and_extract", work.downloadAndExtract),
				}
				if r.separator == "+" {
					fields["repo_metadata"] = starlark.NewBuiltin("repo_metadata", repoMetadata)
				}
				ctx := work.context("repository_ctx", fields)
				var key string
				if fields["repo_metadata"] != nil && !local && !configure && !p.dynamicRepo {
					key = p.repositoryKey(impl, values, environ)
					if repo := work.reuse(key); repo != nil {
						_, err := r.register(prefix, name, repo)
						return err
					}
					work.inputs = repoInputs{}
				}
				result, err := starlark.Call(thread, impl, starlark.Tuple{ctx}, nil)
				if err != nil {
					return err
				}
				repo, err := work.finish()
				if err != nil {
					return err
				}
				if result == reproducibleRepo && !p.dynamicRepo {
					work.remember(key, repo)
				}
				_, err = r.register(prefix, name, repo)
				return err
			}
			return starlark.None, nil
		}), nil
	}
}

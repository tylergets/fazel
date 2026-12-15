package build

import (
	"crypto"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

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

func httpRules(archive, file builtinFunc) starlark.StringDict {
	return starlark.StringDict{
		"http_archive": starlark.NewBuiltin("http_archive", archive),
		"http_file":    starlark.NewBuiltin("http_file", file),
		"http_jar":     starlark.NewBuiltin("http_jar", file),
	}
}

// Keep the digest in the recipe so a worker can verify the file when needed.
func (r *resolver) httpFile(prefix string) builtinFunc {
	return func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name, digest, integrity, single, canonical string
		pkg, filename := "file", "downloaded"
		var executable bool
		var urls stringList
		params := []any{"name", &name, "urls?", &urls, "url?", &single, "sha256?", &digest, "integrity?", &integrity, "canonical_id?", &canonical}
		if fn.Name() == "http_jar" {
			pkg, filename = "jar", "downloaded.jar"
			params = append(params, "downloaded_file_name?", &filename)
		} else {
			params = append(params, "downloaded_file_path?", &filename, "executable?", &executable)
		}
		if err := starlark.UnpackArgs(fn.Name(), args, omitNone(kwargs), params...); err != nil {
			return nil, err
		}
		if single != "" {
			urls = append([]string{single}, urls...)
		}
		if integrity != "" {
			if digest != "" {
				return nil, fmt.Errorf("@%s: specify only one of sha256 and integrity", name)
			}
			algorithm, sum, err := parseIntegrity(integrity)
			if err != nil {
				return nil, err
			}
			if algorithm != crypto.SHA256 {
				return nil, fmt.Errorf("@%s requires SHA-256 integrity", name)
			}
			digest = hex.EncodeToString(sum)
		}
		if data, err := hex.DecodeString(digest); err != nil || len(data) != 32 || len(urls) == 0 {
			return nil, fmt.Errorf("@%s requires a URL and SHA-256", name)
		}
		digest = strings.ToLower(digest)
		u, err := url.Parse(urls[0])
		if err != nil || !validPath(path.Base(u.Path)) {
			return nil, fmt.Errorf("invalid %s URL %q", fn.Name(), urls[0])
		}
		if !validPath(filename) || filename == "BUILD" || filename == "BUILD.bazel" || filename == "file" || filename == "jar" && pkg == "jar" {
			return nil, fmt.Errorf("invalid %s filename %q", fn.Name(), filename)
		}
		build := fmt.Sprintf(`package(default_visibility=["//visibility:public"])
exports_files([%q])
filegroup(name="file", srcs=[%q])`, filename, filename)
		if pkg == "jar" {
			build += fmt.Sprintf("\njava_import(name=\"jar\", jars=[%q])", filename)
		}
		if prefix == "" {
			if _, exists := r.imports[""][name]; exists {
				return nil, fmt.Errorf("duplicate repository @%s", name)
			}
			r.imports[""][name] = repoImport{name: name}
			r.imports[name] = r.imports[""]
		}
		npm, release := npmURL(urls[0]), releaseURL(urls[0])
		if pkg == "jar" || executable || filename != "downloaded" || npm != "" || release != "" {
			// Keep unselected platforms lazy and never chmod the distdir.
			file := repoFile{Download: &downloadedFile{File: path.Base(u.Path), SHA256: digest, NPM: npm, Release: release}}
			if executable {
				file.Exec = 0111
			}
			return r.register(prefix, name, &repository{Generated: map[string]repoFile{
				pkg + "/BUILD":       {Data: []byte(build)},
				pkg + "/" + filename: file,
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
			values, err := r.repoAttributes(from, fn.Name(), schema, args, kwargs, prefix)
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
				work := repoWork{resolver: r, environ: environ, name: full}
				thread.SetLocal("repository", &work)
				defer work.close()
				fields := starlark.StringDict{
					"attr": record("attr", values), "name": values["name"],
					"file":                 starlark.NewBuiltin("file", work.file),
					"symlink":              starlark.NewBuiltin("symlink", work.symlink),
					"template":             starlark.NewBuiltin("template", work.template),
					"delete":               starlark.NewBuiltin("delete", work.delete),
					"download_and_extract": starlark.NewBuiltin("download_and_extract", work.downloadAndExtract),
					"repo_metadata":        starlark.NewBuiltin("repo_metadata", repoMetadata),
				}
				ctx := work.context("repository_ctx", fields)
				var key string
				if !local && !configure && !p.dynamicRepo {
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

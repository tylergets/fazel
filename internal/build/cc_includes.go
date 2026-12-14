package build

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// Preserve the compiler-visible include paths, including __FILE__ expansions.
// The graph schedules and hashes the original artifacts, not the symlinks.
func (c *ccInfo) mapHeaders(bin string, l label, opts *ccAttrs, headers []string) error {
	strip := strings.TrimLeft(opts.strip, "/")
	if strip == "." {
		strip = ""
	}
	if (strip != "" && !validPath(strip)) || (opts.prefix != "" && !validPath(opts.prefix)) {
		return fmt.Errorf("invalid include prefix %q or strip prefix %q", opts.prefix, opts.strip)
	}
	base := l.pkg
	repo, pkg := splitRepository(l.pkg)
	if strings.HasPrefix(opts.strip, "/") {
		base = ""
		pkg = ""
		if repo != "" {
			base = "external/" + repo
		}
	}
	if strip == "" && pkg == "" && opts.prefix == "" {
		return nil
	}
	base = path.Join(base, strip)
	if base != "" {
		base += "/"
	}
	root := bin + path.Join(l.pkg, "_virtual_includes", l.name)
	c.virtual = make(map[string]string, len(headers))
	for _, file := range headers {
		rel, ok := strings.CutPrefix(strings.TrimPrefix(file, bin), base)
		if !ok {
			return fmt.Errorf("header %s is outside strip prefix %s", file, base)
		}
		name := path.Join(root, opts.prefix, rel)
		if old := c.virtual[name]; old != "" && old != file {
			return fmt.Errorf("conflicting headers for %s: %s and %s", name, old, file)
		}
		c.virtual[name] = file
	}
	c.flags = append(c.flags, "-I"+root)
	return nil
}

type virtualHeaderKey string

func (e *executor) stageVirtualHeaders(dir string, headers map[string]string) error {
	for name, file := range headers {
		link := func() error {
			if _, ok := relativeFile(name, e.binPrefix); !ok || !validPath(name) || !strings.Contains(name, "/_virtual_includes/") || e.files[file] == nil {
				return fmt.Errorf("invalid virtual header %s -> %s", name, file)
			}
			dest := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			target, err := filepath.Rel(filepath.Dir(name), file)
			if err != nil {
				return err
			}
			return os.Symlink(target, dest)
		}
		if e.local {
			key := virtualHeaderKey(name)
			once, ok := e.tools.Load(key)
			if !ok {
				once, _ = e.tools.LoadOrStore(key, sync.OnceValue(link))
			}
			link = once.(func() error)
		}
		if err := link(); err != nil {
			return err
		}
	}
	return nil
}

// Bazel expands Make variables before tokenizing copts and args. Quotes group text
// but aren't passed to GCC. No shell command is executed here.
func (a *analyzer) expandTokens(pkg string, options []string, locations map[label][]string, vars map[string]string, runfiles bool) ([]string, error) {
	var result []string
	for _, opt := range options {
		if strings.Contains(opt, "$") {
			ctx := makeContext{analyzer: a, pkg: pkg, binPrefix: a.binPrefix(), locations: locations, vars: vars, runfiles: runfiles}
			expanded, err := ctx.expand(opt, 0)
			if err != nil {
				return nil, err
			}
			opt = expanded
		}
		if opt != "" && !strings.ContainsAny(opt, " \t'\"\\") {
			result = append(result, opt)
			continue
		}
		var token strings.Builder
		var quote byte
		quoted := false
		for i := 0; i < len(opt); i++ {
			ch := opt[i]
			switch {
			case quote == 0 && (ch == ' ' || ch == '\t'):
				if quoted || token.Len() > 0 {
					result = append(result, token.String())
					token.Reset()
					quoted = false
				}
			case quote == 0 && (ch == '\'' || ch == '"'):
				quote, quoted = ch, true
			case quote != 0 && ch == quote:
				quote = 0
			case ch == '\\' && quote != '\'':
				i++
				if i == len(opt) {
					return nil, fmt.Errorf("trailing backslash in argument %q", opt)
				}
				if quote == '"' && opt[i] != '\\' && opt[i] != '"' {
					token.WriteByte('\\')
				}
				token.WriteByte(opt[i])
			default:
				token.WriteByte(ch)
			}
		}
		if quote != 0 {
			return nil, fmt.Errorf("unterminated quote in argument %q", opt)
		}
		if quoted || token.Len() > 0 {
			result = append(result, token.String())
		}
	}
	return result, nil
}

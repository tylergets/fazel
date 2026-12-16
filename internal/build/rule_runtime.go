package build

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

type ruleFragments struct {
	apple, cpp, platform, coverage, proto, py, bazelPy bool
}

// Without --protocopt or suffix overrides these values are identical in
// every configuration. Starlark receives immutable lists, not tuples.
var protoFragment = func() starlark.Value {
	f := record("proto", starlark.StringDict{
		"experimental_protoc_opts":         starlark.NewList(nil),
		"cc_proto_library_header_suffixes": stringList{".pb.h"}.list(),
		"cc_proto_library_source_suffixes": stringList{".pb.cc"}.list(),
	})
	f.Freeze()
	return f
}()

// Bazel defaults on Linux, with automatic __init__.py creation enabled.
var pyFragment = record("py", starlark.StringDict{
	"build_python_zip":            starlark.False,
	"default_to_explicit_init_py": starlark.False,
})

var bazelPyFragment = record("bazel_py", starlark.StringDict{
	"python_path":                    starlark.String("python"),
	"python_import_all_repositories": starlark.True,
})

func parseFragments(names stringList) (ruleFragments, bool) {
	var f ruleFragments
	for _, name := range names {
		switch name {
		case "apple":
			f.apple = true
		case "cpp":
			f.cpp = true
		case "platform":
			f.platform = true
		case "coverage":
			f.coverage = true
		case "proto":
			f.proto = true
		case "py":
			f.py = true
		case "bazel_py":
			f.bazelPy = true
		default:
			return ruleFragments{}, false
		}
	}
	return f, true
}

// Preserve the configured file views for aspects without retaining the
// entire rule context or resolving any of the labels again.
type configuredFiles struct {
	files            fileAttributes
	file, executable *starlarkstruct.Struct
}

// Provider-only libraries usually access just ctx.attr and ctx.files. Bind
// the action methods only when an implementation actually uses ctx.actions.
type ruleContext struct {
	configuredFiles
	rule       *starlarkstruct.Struct // underlying rule for an aspect
	fragments  ruleFragments
	features   featureRequests
	split      *starlarkstruct.Struct
	setting    starlark.Value
	actions    *ruleActions
	methods    starlark.Value
	attr       *starlarkstruct.Struct
	outputs    *ruleOutputs
	metadata   *metadataEdge
	locations  map[label][]locationSource
	toolchains starlark.Value
	locked     bool
}

func (*ruleContext) Type() string          { return "ctx" }
func (*ruleContext) String() string        { return "<ctx>" }
func (*ruleContext) Freeze()               {}
func (*ruleContext) Truth() starlark.Bool  { return true }
func (*ruleContext) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: ctx") }
func (c *ruleContext) AttrNames() []string {
	names := []string{"actions", "attr", "bin_dir", "build_file_path", "build_setting_value", "configuration", "coverage_instrumented", "created_actions", "disabled_features", "exec_groups", "executable", "expand_location", "expand_make_variables", "features", "file", "files", "fragments", "genfiles_dir", "info_file", "label", "outputs", "runfiles", "split_attr", "target_platform_has_constraint", "toolchains", "var", "version_file", "workspace_name"}
	if c.rule != nil {
		names = append(names, "rule")
	}
	return names
}

func (c *ruleContext) Attr(name string) (starlark.Value, error) {
	if c.locked {
		return nil, fmt.Errorf("cannot access rule context from a subrule")
	}
	switch name {
	case "rule":
		if c.rule != nil {
			return c.rule, nil
		}
	case "features", "disabled_features":
		return c.features.names(name == "disabled_features"), nil
	case "fragments":
		a := c.actions.analyzer
		fragments := starlark.StringDict{}
		if c.fragments.apple {
			fragments["apple"] = a.appleFragment()
		}
		if c.fragments.cpp {
			fragments["cpp"] = a.cppFragment()
		}
		if c.fragments.coverage {
			fragments["coverage"] = record("coverage", starlark.StringDict{"output_generator": starlark.None})
		}
		if c.fragments.proto {
			fragments["proto"] = protoFragment
		}
		// Bazel 9 accepts both declarations but leaves these flags to
		// Starlark build settings in rules_python.
		if !strings.HasPrefix(a.bazelVersion, "9.") {
			if c.fragments.py {
				fragments["py"] = pyFragment
			}
			if c.fragments.bazelPy {
				fragments["bazel_py"] = bazelPyFragment
			}
		}
		if c.fragments.platform {
			var target starlark.Value = a.defaultPlatform()
			if platforms, ok := a.settings[platformsOption].(*starlark.List); ok && platforms.Len() != 0 {
				target = platforms.Index(0)
			}
			fragments["platform"] = record("platform", starlark.StringDict{
				"platform": target, "host_platform": labelValue{hostPlatform},
			})
		}
		return record("fragments", fragments), nil
	case "info_file":
		return &ruleFile{name: stableStatus, short: "stable-status.txt"}, nil
	case "version_file":
		return &ruleFile{name: volatileStatus, short: "volatile-status.txt"}, nil
	case "bin_dir", "genfiles_dir":
		return record("root", starlark.StringDict{"path": starlark.String(strings.TrimSuffix(c.actions.analyzer.binPrefix(), "/"))}), nil
	case "build_file_path":
		return starlark.String(c.actions.analyzer.files[c.actions.owner.pkg].name), nil
	case "configuration":
		a := c.actions.analyzer
		if a.config == nil {
			env := starlark.NewDict(1)
			env.SetKey(starlark.String("PATH"), starlark.String(repositoryToolPath(a.graph.RepoEnv)))
			env.Freeze()
			a.config = record("configuration", starlark.StringDict{
				"coverage_enabled": starlark.False, "default_shell_env": env,
				"host_path_separator":             starlark.String(":"),
				"is_tool_configuration":           constantBuiltin("is_tool_configuration", starlark.Bool(a.isExec())),
				"is_sibling_repository_layout":    constantBuiltin("is_sibling_repository_layout", starlark.False),
				"has_separate_genfiles_directory": constantBuiltin("has_separate_genfiles_directory", starlark.False),
			})
		}
		return a.config, nil
	case "coverage_instrumented":
		return starlark.NewBuiltin(name, func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var target *dependency
			return starlark.False, starlark.UnpackArgs(fn.Name(), args, kwargs, "target??", &target)
		}), nil
	case "target_platform_has_constraint":
		return starlark.NewBuiltin(name, func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var info constraintInfo
			if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "constraintValue", &info); err != nil {
				return nil, err
			}
			if info.Constructor() != constraintValueInfo {
				return nil, fmt.Errorf("expected ConstraintValueInfo")
			}
			return starlark.Bool(c.actions.analyzer.matchesConstraint(info)), nil
		}), nil
	case "expand_make_variables":
		return starlark.NewBuiltin(name, c.actions.expandMakeVariables), nil
	case "build_setting_value":
		return c.setting, nil
	case "split_attr":
		if c.split == nil {
			return record("split_attr", nil), nil
		}
		return c.split, nil
	case "var":
		a := c.actions.analyzer
		extra := c.actions.templateVars
		if len(extra) == 0 && a.vars != nil {
			return a.vars, nil
		}
		vars := starlark.NewDict(4 + len(extra))
		bin := starlark.String(strings.TrimSuffix(a.binPrefix(), "/"))
		vars.SetKey(starlark.String("TARGET_CPU"), starlark.String(a.targetCPU()))
		vars.SetKey(starlark.String("COMPILATION_MODE"), starlark.String(a.opts.Mode))
		vars.SetKey(starlark.String("BINDIR"), bin)
		vars.SetKey(starlark.String("GENDIR"), bin)
		for _, name := range slices.Sorted(maps.Keys(extra)) {
			vars.SetKey(starlark.String(name), starlark.String(extra[name]))
		}
		vars.Freeze()
		// A template provider belongs to this rule, not the configuration.
		if len(extra) == 0 {
			a.vars = vars
		}
		return vars, nil
	case "attr":
		if c.metadata != nil {
			return &metadataView{c.attr, c.metadata, false}, nil
		}
		return c.attr, nil
	case "files":
		if c.metadata != nil {
			return &metadataView{&c.files, c.metadata, true}, nil
		}
		return &c.files, nil
	case "file":
		return c.file, nil
	case "outputs":
		if c.outputs != nil {
			return c.outputs, nil
		}
	case "executable":
		return c.executable, nil
	case "label":
		return labelValue{c.actions.owner}, nil
	case "toolchains":
		return c.toolchains, nil
	case "exec_groups":
		if c.actions.execGroups == nil {
			return emptyDict, nil
		}
		return c.actions.execGroups, nil
	case "actions":
		if c.methods == nil {
			c.methods = &actionMethods{c.actions.builtins(), c}
		}
		return c.methods, nil
	case "created_actions":
		return starlark.NewBuiltin(name, c.actions.createdActions), nil
	case "runfiles":
		return starlark.NewBuiltin(name, c.makeRunfiles), nil
	case "expand_location":
		return starlark.NewBuiltin(name, c.expandLocation), nil
	case "workspace_name":
		ws, err := c.actions.analyzer.graph.workspace()
		return starlark.String(ws), err
	}
	return nil, nil
}

// Bazel only predeclares the legacy executable if the implementation
// accesses ctx.outputs.executable. Other rules can choose their own name.
type ruleOutputs struct {
	*starlarkstruct.Struct
	names   stringList
	actions *ruleActions
	legacy  *ruleFile
}

func (o *ruleOutputs) Attr(name string) (starlark.Value, error) {
	if name != "executable" || o.actions == nil {
		return o.Struct.Attr(name)
	}
	if o.legacy == nil {
		file, err := o.actions.declare(o.actions.owner.name, "declare_file")
		if err != nil {
			return nil, err
		}
		o.legacy = file
	}
	return o.legacy, nil
}

func (o *ruleOutputs) AttrNames() []string {
	names := o.Struct.AttrNames()
	if o.actions != nil {
		names = append(names, "executable")
	}
	return names
}

func (c *ruleContext) checkExecutable(t *target) error {
	o := c.outputs
	// executable=True makes the output mandatory and enables the legacy
	// ctx.outputs.executable. Other rules can still supply their own
	// executable via DefaultInfo, e.g. rules_python's interpreter programs.
	if o.actions == nil && len(t.programs) == 0 {
		return nil
	}
	if o.legacy != nil {
		if len(t.programs) != 0 && t.programs[0] != o.legacy.name {
			return fmt.Errorf("DefaultInfo.executable conflicts with ctx.outputs.executable")
		}
		t.programs = []string{o.legacy.name}
	}
	if len(t.programs) != 1 || c.actions.outputs[t.programs[0]].producer == nil {
		return fmt.Errorf("executable rule must produce its own executable")
	}
	if t.defaults == nil && !slices.Contains(t.files, t.programs[0]) {
		t.files = append(t.files, t.programs[0])
	}
	return nil
}

// Keep the original Files and declaration order for Starlark consumers
// (notably rules_img). Only the resolved destination map enters the graph.
type runfileLinks struct {
	paths   map[string]string
	entries []*symlinkEntry
}

type symlinkEntry struct {
	name, dest string
	file       *ruleFile
	root       bool
}

func (*symlinkEntry) Type() string            { return "SymlinkEntry" }
func (*symlinkEntry) Truth() starlark.Bool    { return true }
func (*symlinkEntry) Freeze()                 {}
func (*symlinkEntry) AttrNames() []string     { return []string{"path", "target_file"} }
func (e *symlinkEntry) Hash() (uint32, error) { return starlark.String(e.name).Hash() }
func (e *symlinkEntry) String() string {
	return fmt.Sprintf("SymlinkEntry(path = %q, target_file = %s)", e.name, e.file)
}
func (e *symlinkEntry) Attr(name string) (starlark.Value, error) {
	switch name {
	case "path":
		return starlark.String(e.name), nil
	case "target_file":
		return e.file, nil
	}
	return nil, nil
}

func (links *runfileLinks) add(entry *symlinkEntry) error {
	if links.paths == nil {
		links.paths = make(map[string]string)
	}
	if prev := links.paths[entry.dest]; prev != "" {
		if prev != entry.file.name {
			return fmt.Errorf("conflicting runfiles symlink %s: %s and %s", entry.dest, prev, entry.file.name)
		}
		return nil
	}
	links.paths[entry.dest] = entry.file.name
	links.entries = append(links.entries, entry)
	return nil
}

func (links *runfileLinks) merge(other runfileLinks) error {
	for _, entry := range other.entries {
		if err := links.add(entry); err != nil {
			return err
		}
	}
	return nil
}

func (links *runfileLinks) unpack(value starlark.Value, prefix string) error {
	add := func(name string, file *ruleFile) error {
		return links.add(&symlinkEntry{name: name, dest: prefix + name, file: file, root: prefix == ""})
	}
	switch v := value.(type) {
	case *starlark.Dict:
		for key, item := range v.Entries() {
			name, ok := starlark.AsString(key)
			file, valid := item.(*ruleFile)
			if !ok || !validTargetName(name) || !valid {
				return fmt.Errorf("invalid runfiles symlink %s -> %s", key, item)
			}
			if err := add(name, file); err != nil {
				return err
			}
		}
	case *fileSet:
		for _, item := range v.flatten() {
			entry, ok := item.(*symlinkEntry)
			if !ok {
				return fmt.Errorf("expected SymlinkEntry, got %s", item.Type())
			}
			if err := add(entry.name, entry.file); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("expected dict or depset of runfiles symlinks, got %s", v.Type())
	}
	return nil
}

type ruleRunfiles struct {
	// Don't inherit Struct.CompareSameType: a runfiles value is an opaque
	// object, not a *Struct, even when nested in a provider in a depset.
	starlark.HasAttrs
	files                 *fileSet
	links                 runfileLinks
	pythonInits, noLegacy bool
}

func (*ruleRunfiles) Type() string { return "runfiles" }

func runfilesValue(set *fileSet) *ruleRunfiles {
	return &ruleRunfiles{HasAttrs: record("runfiles", starlark.StringDict{"files": set}), files: set}
}

func (r *ruleRunfiles) merge(other *ruleRunfiles) error {
	r.files.transitive = append(r.files.transitive, other.files)
	r.pythonInits = r.pythonInits || other.pythonInits
	r.noLegacy = r.noLegacy || other.noLegacy
	return r.links.merge(other.links)
}

func (*ruleRunfiles) AttrNames() []string {
	return []string{"empty_filenames", "files", "merge", "merge_all", "root_symlinks", "symlinks"}
}

func (r *ruleRunfiles) Attr(name string) (starlark.Value, error) {
	switch name {
	case "empty_filenames":
		empty := new(fileSet)
		if r.pythonInits {
			for _, name := range pythonInitFiles(r.files.appendNames(nil)) {
				empty.direct = append(empty.direct, starlark.String(name))
				empty.elementType = "string"
			}
		}
		return empty, nil
	case "symlinks", "root_symlinks":
		set := new(fileSet)
		for _, entry := range r.links.entries {
			if entry.root == (name == "root_symlinks") {
				set.elementType = entry.Type()
				set.direct = append(set.direct, entry)
			}
		}
		return set, nil
	}
	if name != "merge" && name != "merge_all" {
		return r.HasAttrs.Attr(name)
	}
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var items starlark.Iterable
		if name == "merge" {
			var other *ruleRunfiles
			if err := starlark.UnpackArgs(name, args, kwargs, "other", &other); err != nil {
				return nil, err
			}
			items = starlark.Tuple{other}
		} else if err := starlark.UnpackArgs(name, args, kwargs, "other", &items); err != nil {
			return nil, err
		}
		result := runfilesValue(new(fileSet))
		if err := result.merge(r); err != nil {
			return nil, err
		}
		for item := range starlark.Elements(items) {
			other, ok := item.(*ruleRunfiles)
			if !ok {
				return nil, fmt.Errorf("expected runfiles, got %s", item.Type())
			}
			if err := result.merge(other); err != nil {
				return nil, err
			}
		}
		return result, nil
	}), nil
}

func (c *ruleContext) makeRunfiles(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var files *starlark.List
	var transitive *fileSet
	var roots, symlinks starlark.Value
	var collectData, collectDefault, skipConflicts bool
	if err := starlark.UnpackArgs("runfiles", args, kwargs, "files?", &files, "transitive_files??", &transitive,
		"collect_data?", &collectData, "collect_default?", &collectDefault,
		"symlinks?", &symlinks, "root_symlinks?", &roots, "skip_conflict_checking?", &skipConflicts); err != nil {
		return nil, err
	}
	set := new(fileSet)
	if files != nil {
		for item := range files.Elements() {
			if _, ok := item.(*ruleFile); !ok {
				return nil, fmt.Errorf("expected File in runfiles, got %s", item.Type())
			}
			set.direct = append(set.direct, item)
		}
	}
	if transitive != nil {
		if transitive.elementType != "" {
			return nil, fmt.Errorf("runfiles requires a file depset")
		}
		set.transitive = []*fileSet{transitive}
	}
	result := runfilesValue(set)
	if symlinks != nil && symlinks.Truth() {
		ws, err := c.actions.analyzer.graph.workspace()
		if err != nil {
			return nil, err
		}
		if err := result.links.unpack(symlinks, ws+"/"); err != nil {
			return nil, err
		}
	}
	if roots != nil {
		if err := result.links.unpack(roots, ""); err != nil {
			return nil, err
		}
	}
	// Both collection modes put data outputs and their data runfiles
	// first. The flag chooses which runfiles to inherit from srcs and deps.
	collect := func(data bool, keys ...string) error {
		for _, key := range keys {
			v, _ := c.attr.Attr(key)
			list, ok := v.(*starlark.List)
			if !ok {
				continue
			}
			for item := range list.Elements() {
				d, ok := item.(*dependency)
				if !ok {
					continue
				}
				if key == "data" {
					set.transitive = append(set.transitive, d.files)
				}
				if d.runtime != nil || data && d.outputsAsData {
					if err := result.merge(d.runfiles(data)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if collectData || collectDefault {
		if err := collect(true, "data"); err != nil {
			return nil, err
		}
	}
	if collectData {
		if err := collect(true, "srcs", "deps"); err != nil {
			return nil, err
		}
	}
	if collectDefault {
		if err := collect(false, "srcs", "deps"); err != nil {
			return nil, err
		}
	}
	return result, nil
}

var locationPattern = regexp.MustCompile(`\$\((location|execpath|rootpath|rlocationpath)s? [^)]*\)`)

func (s *ruleActions) expandMakeVariables(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var attr, input string
	var extra *starlark.Dict
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "attribute_name", &attr, "command", &input, "additional_substitutions", &extra); err != nil {
		return nil, err
	}
	vars := make(map[string]string, extra.Len()+len(s.templateVars))
	maps.Copy(vars, s.templateVars)
	for _, pair := range extra.Items() {
		k, keyOK := starlark.AsString(pair[0])
		v, valOK := starlark.AsString(pair[1])
		if !keyOK || !valOK {
			return nil, fmt.Errorf("%s requires string substitutions", attr)
		}
		vars[k] = v
	}
	ctx := makeContext{analyzer: s.analyzer, pkg: s.owner.pkg, binPrefix: s.analyzer.binPrefix(), substitutions: vars}
	result, err := ctx.expand(input, 0)
	return starlark.String(result), err
}

type locationSource struct {
	path  string
	files *fileSet
}

// Index configured edges once per rule, only on first use. Keep depsets
// lazy: asking for a single output must not flatten an entire input graph.
func (c *ruleContext) indexLocations() {
	s := c.actions
	index := make(map[label][]locationSource)
	// Output labels belong to the rule, even when the caller supplies
	// targets. Dynamic declarations and aspect outputs have no BUILD label.
	if c.outputs != nil {
		for _, name := range c.outputs.names {
			index[label{s.owner.pkg, name}] = []locationSource{{path: s.analyzer.binPrefix() + path.Join(s.owner.pkg, name)}}
		}
	}
	attrs := c.attr
	if c.rule != nil {
		v, _ := c.rule.Attr("attr")
		attrs = v.(*starlarkstruct.Struct)
	}
	for _, name := range []string{"srcs", "deps", "implementation_deps", "tools"} {
		v, _ := attrs.Attr(name)
		list, ok := v.(*starlark.List)
		if !ok {
			continue
		}
		for item := range list.Elements() {
			dep, ok := item.(*dependency)
			if !ok {
				continue
			}
			src := locationSource{files: dep.files}
			if name != "srcs" && dep.runtime != nil && dep.runtime.program != "" {
				src = locationSource{path: dep.runtime.program}
			}
			index[dep.label] = append(index[dep.label], src)
			if dep.actual != nil {
				index[*dep.actual] = append(index[*dep.actual], src)
			}
		}
	}
	c.locations = index
}

func (c *ruleContext) expandLocation(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var input string
	var targets *starlark.List
	if err := starlark.UnpackArgs("expand_location", args, kwargs, "input", &input, "targets?", &targets); err != nil {
		return nil, err
	}
	match := locationPattern.FindStringIndex(input)
	var extra map[label]*fileSet
	if targets != nil {
		if match != nil {
			extra = make(map[label]*fileSet, targets.Len())
		}
		for item := range targets.Elements() {
			dep, ok := item.(*dependency)
			if !ok {
				return nil, fmt.Errorf("expected Target in expand_location")
			}
			if extra != nil {
				extra[dep.label] = dep.files
			}
		}
	}
	if match == nil {
		return starlark.String(input), nil
	}
	if c.locations == nil {
		c.indexLocations()
	}
	s := c.actions
	ctx := makeContext{analyzer: s.analyzer, pkg: s.owner.pkg, binPrefix: s.analyzer.binPrefix()}
	ctx.lookup = func(l label) ([]string, bool) {
		var files []string
		set := extra[l]
		if set != nil {
			files = set.appendNames(files)
		}
		for _, src := range c.locations[l] {
			if src.files == nil {
				files = append(files, src.path)
			} else if src.files != set {
				files = src.files.appendNames(files)
			}
		}
		return files, set != nil || len(c.locations[l]) != 0
	}
	// Only expand location expressions; ordinary shell dollars stay literal.
	var result strings.Builder
	for ; match != nil; match = locationPattern.FindStringIndex(input) {
		result.WriteString(input[:match[0]])
		value, err := ctx.expand(input[match[0]:match[1]], 0)
		if err != nil {
			return nil, err
		}
		result.WriteString(value)
		input = input[match[1]:]
	}
	result.WriteString(input)
	return starlark.String(result.String()), nil
}

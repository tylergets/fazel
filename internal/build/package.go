package build

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"fazel/internal/cache"
	"go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

type label struct{ pkg, name string }

func (l label) String() string { return "//" + l.pkg + ":" + l.name }

var simpleName = regexp.MustCompile(`^[a-zA-Z0-9_./+~-]+$`)

// Large toolchain hubs validate the same label alphabet thousands of times
// per configuration. Leave path component validation to fs.ValidPath.
var labelBytes = func() [256]bool {
	var allowed [256]bool
	for _, c := range "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./+~@-" {
		allowed[c] = true
	}
	return allowed
}()

func validLabelPath(name string, allowSpace bool) bool {
	for i := 0; i < len(name); i++ {
		if !labelBytes[name[i]] && !(allowSpace && name[i] == ' ') {
			return false
		}
	}
	return name != "." && fs.ValidPath(name)
}

func validPath(name string) bool {
	// Scoped npm packages use @ inside a path, after the repository
	// qualifier (if any) has already been separated from a label.
	return validLabelPath(name, false)
}

// A target (including a globbed source) can contain spaces even though a
// repository qualifier cannot.
func validTargetName(name string) bool {
	return validLabelPath(name, true)
}

func parseLabel(pkg, text string) (label, error) {
	name := strings.TrimPrefix(text, ":")
	if absolute, ok := strings.CutPrefix(text, "//"); ok {
		var explicit bool
		pkg, name, explicit = strings.Cut(absolute, ":")
		if !explicit {
			name = path.Base(pkg)
		}
	}
	if (pkg != "" && !validPath(pkg)) || !validTargetName(name) {
		return label{}, fmt.Errorf("invalid or external label %q", text)
	}
	return label{pkg, name}, nil
}

type rule struct {
	selectErr                                        error
	pendingSelect                                    *[]starlark.Tuple
	kind, name, actual, cmd, message                 string
	srcs, tools, outs, data, tests, tags, visibility stringList
	runtimeDeps                                      stringList
	templateDeps                                     stringList
	args                                             stringList
	main                                             string
	executable                                       bool
	shardCount                                       int32 // explicit test attribute; zero also means omitted
	cc                                               *ccAttrs
	java                                             *javaAttrs
	proto                                            *protoAttrs
	custom                                           *customRule
	metadata                                         *metadataEdge
	platform                                         *platformAttrs
	flag                                             *featureFlag
	labelDefault                                     *labelText
	toolchainType                                    string
	targetSettings                                   stringList
	outputGroup                                      string
	execConstraints, targetConstraints               stringList
	packages                                         stringList
}

func (r *rule) isTest() bool { return strings.HasSuffix(r.kind, "_test") || r.kind == "test_suite" }
func (a *analyzer) visible(r *rule, owner, pkg string) bool {
	for _, v := range r.visibility {
		switch v {
		case "//visibility:public", "@@//visibility:public":
			return true
		case "//visibility:private", "@@//visibility:private":
			continue
		}
		// Gazelle grants internal packages to sibling Go modules by their
		// apparent names. Resolve in the owner's mapping without fetching
		// every repository mentioned in the visibility list.
		group, err := a.parseLabelMode(owner, v, true)
		if err != nil {
			continue
		}
		switch group.name {
		case "__pkg__":
			if pkg == group.pkg {
				return true
			}
			continue
		case "__subpackages__":
			repo, base := splitRepository(group.pkg)
			from, rel := splitRepository(pkg)
			if repo == from && (base == "" || rel == base || strings.HasPrefix(rel, base+"/")) {
				return true
			}
			continue
		}
		f, err := a.load(group.pkg)
		if err != nil {
			continue
		}
		g := f.rules[group.name]
		if g != nil && g.kind == "package_group" && g.matchesPackage(group.pkg, pkg) {
			return true
		}
	}
	return false
}

func (r *rule) matchesPackage(owner, pkg string) bool {
	repo, _ := splitRepository(owner)
	from, pkg := splitRepository(pkg)
	if repo != from {
		return slices.Contains(r.packages, "public")
	}
	match := false
	for _, spec := range r.packages {
		pattern, exclude := strings.CutPrefix(spec, "-")
		base, tree := strings.CutSuffix(pattern, "/...")
		if pattern == "public" || pattern == "//..." || base == "//"+pkg || (tree && strings.HasPrefix("//"+pkg, base+"/")) {
			if exclude {
				return false
			}
			match = true
		}
	}
	return match
}

type stringList []string

// Native label attributes also accept Label values from macros. Keep
// their canonical repository so later resolution skips the caller's mapping.
type labelText string

func (l *labelText) Unpack(v starlark.Value) error {
	switch item := v.(type) {
	case labelValue:
		*l = labelText(item.String())
	case starlark.String:
		*l = labelText(item)
	default:
		return fmt.Errorf("expected label, got %s", v.Type())
	}
	return nil
}

type labelList stringList

func (sl *labelList) Unpack(v starlark.Value) error {
	var list starlark.Indexable
	switch v := v.(type) {
	case *starlark.List, starlark.Tuple:
		list = v.(starlark.Indexable)
	default:
		return fmt.Errorf("expected list, got %s", v.Type())
	}
	*sl = make(labelList, list.Len())
	for i := range *sl {
		if err := (*labelText)(&(*sl)[i]).Unpack(list.Index(i)); err != nil {
			return fmt.Errorf("index %d: %w", i, err)
		}
	}
	return nil
}

func (sl *stringList) Unpack(v starlark.Value) error {
	list, ok := v.(*starlark.List)
	if !ok {
		return fmt.Errorf("expected list, got %s", v.Type())
	}
	*sl = make([]string, list.Len())
	for i := range *sl {
		s, ok := starlark.AsString(list.Index(i))
		if !ok {
			return fmt.Errorf("expected string at index %d", i)
		}
		(*sl)[i] = s
	}
	return nil
}

type configCondition struct {
	match, resolved bool
	err             error
	flags           []flagMatch
	constraints     labelList
	options         []string
}

type flagMatch struct{ key, value string }

type loader struct {
	transitionOutputs map[string]bool // only while assembling a rule transition's attr
	features          featureRequests
	configured        bool // may resolve providers referenced by config_setting
	ruleNames         map[*starlark.Builtin]string
	repoCode          string
	repoLabels        []string
	dynamicRepo       bool
	loadAccess        map[string]*rule
	httpRules         starlark.StringDict
	a                 *analyzer
	pkg               string
	rules             map[string]*rule
	visibility        stringList
	metadata          labelList
	conditions        map[string]configCondition
	modules           map[string]starlark.StringDict
	env               starlark.StringDict
	pending           []pendingRule
	schemas           map[*starlark.Builtin]*starlark.Dict
}

type pendingRule struct {
	fn     *starlark.Builtin
	kwargs []starlark.Tuple
}

var errForwardCondition = errors.New("unknown or cyclic select condition")
var errNoMatch = errors.New("no matching select condition")
var errTransitionSelect = errors.New("select reads an output of the rule transition")

// A BUILD file may declare config_setting or an alias after its consumers.
// Retain only the declarations that still need a local condition.
func (p *loader) deferRule(fn *starlark.Builtin, kwargs []starlark.Tuple, err error) (starlark.Value, error) {
	if errors.Is(err, errFeatureFlag) || errors.Is(err, errNoMatch) || errors.Is(err, errPendingFlag) {
		return p.indexRule(&rule{kind: fn.Name(), selectErr: err}, kwargs)
	}
	if !errors.Is(err, errForwardCondition) {
		return nil, err
	}
	p.pending = append(p.pending, pendingRule{fn, kwargs})
	return starlark.None, nil
}

func unsupportedBuiltin(_ *starlark.Thread, fn *starlark.Builtin, _ starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
	return nil, fmt.Errorf("%s is unsupported", fn.Name())
}

func (a *analyzer) newLoader(pkg string) *loader {
	p := &loader{a: a, pkg: pkg, rules: make(map[string]*rule), conditions: make(map[string]configCondition), modules: make(map[string]starlark.StringDict)}
	env := starlark.StringDict{}
	for _, kind := range []string{"filegroup", "genrule", "alias", "sh_binary", "sh_test", "sh_library", "py_binary", "py_library", "py_test", "test_suite", "cc_library", "cc_binary", "cc_test", "java_binary", "java_library", "java_import", "java_plugin", "java_test", "package_group", "toolchain"} {
		env[kind] = starlark.NewBuiltin(kind, p.declare)
	}
	for _, name := range []string{"package", "licenses", "exports_files", "config_setting", "select", "glob", "subpackages", "package_name", "repository_name"} {
		env[name] = starlark.NewBuiltin(name, p.builtin)
	}
	env["label_flag"] = starlark.NewBuiltin("label_flag", p.declare)
	env["label_setting"] = starlark.NewBuiltin("label_setting", p.declare)
	env["config_feature_flag"] = starlark.NewBuiltin("config_feature_flag", p.declare)
	env["starlark_doc_extract"] = starlark.NewBuiltin("starlark_doc_extract", p.declare)
	env["toolchain_type"] = starlark.NewBuiltin("toolchain_type", p.declare)
	env["platform"] = starlark.NewBuiltin("platform", p.declare)
	env["constraint_setting"] = starlark.NewBuiltin("constraint_setting", p.declare)
	env["constraint_value"] = starlark.NewBuiltin("constraint_value", p.declare)
	for _, name := range []string{"proto_library", "cc_proto_library", "proto_lang_toolchain", "java_proto_library", "java_lite_proto_library"} {
		env[name] = starlark.NewBuiltin(name, p.declare)
	}
	// rules_python and rules_cc compatibility modules re-export the full
	// native rule family even for consumers loading only a provider.
	env["cc_toolchain_alias"] = starlark.NewBuiltin("cc_toolchain_alias", p.declare)
	for _, name := range []string{"cc_toolchain", "cc_libc_top_alias", "cc_import"} {
		env[name] = starlark.NewBuiltin(name, p.unsupportedRule)
	}
	for _, name := range []string{"py_runtime", "cc_shared_library", "objc_import", "objc_library", "fdo_prefetch_hints", "fdo_profile", "memprof_profile", "propeller_optimize"} {
		env[name] = starlark.NewBuiltin(name, unsupportedBuiltin)
	}
	env["bazel_version"] = starlark.String(a.bazelVersion)
	for _, name := range []string{"module_name", "module_version", "package_relative_label", "repo_name"} {
		env[name] = starlark.NewBuiltin(name, p.builtin)
	}
	// rules_shell uses this capability check to choose between Bazel's
	// embedded Bash library and its own implementation on Bazel 9.
	shBinary, shLibrary, shTest := env["sh_binary"], env["sh_library"], env["sh_test"]
	if strings.HasPrefix(a.bazelVersion, "9.") {
		delete(env, "sh_binary")
		delete(env, "sh_library")
		delete(env, "sh_test")
	} else {
		for _, kind := range []string{"java_package_configuration", "java_runtime", "java_toolchain"} {
			env[kind] = starlark.NewBuiltin(kind, p.unsupportedRule)
		}
	}
	env["native"] = starlarkstruct.FromStringDict(starlark.String("native"), env)
	env["sh_binary"], env["sh_library"], env["sh_test"] = shBinary, shLibrary, shTest
	delete(env, "bazel_version")
	env["str"] = starlark.NewBuiltin("str", p.formatValue)
	env["repr"] = starlark.NewBuiltin("repr", p.formatValue)
	env["macro"] = starlark.NewBuiltin("macro", p.defineMacro)
	env["exec_group"] = starlark.NewBuiltin("exec_group", defineExecGroup)
	env["aspect"] = starlark.NewBuiltin("aspect", p.defineAspect)
	env["testing"] = record("testing", starlark.StringDict{
		"ExecutionInfo":   &provider{key: "ExecutionInfo"},
		"TestEnvironment": starlark.NewBuiltin("TestEnvironment", newRunEnvironment),
	})
	env["coverage_common"] = coverageCommon
	env["InstrumentedFilesInfo"] = instrumentedFilesInfo
	env["RunEnvironmentInfo"] = runEnvironmentInfo
	env["Actions"] = actionsProvider
	env["CcInfo"] = ccInfoProvider
	for _, name := range []string{"AnalysisFailureInfo", "AnalysisTestResultInfo", "PyInfo", "PyRuntimeInfo", "PyCcLinkParamsProvider", "JavaInfo", "JavaPluginInfo", "ProtoInfo", "OutputGroupInfo", "CcToolchainConfigInfo", "CcSharedLibraryInfo", "CcSharedLibraryHintInfo", "PackageSpecificationInfo", "DebugPackageInfo"} {
		env[name] = &provider{key: name}
	}
	env["py_internal"] = pythonInternal(env["PackageSpecificationInfo"])
	env["android_common"] = androidCommon
	env["cc_proto_aspect"] = record("aspect", nil)
	env["subrule"] = starlark.NewBuiltin("subrule", p.defineSubrule)
	env["proto_common_do_not_use"] = record("proto_common", starlark.StringDict{
		"ProtoLangToolchainInfo":                         &provider{key: "ProtoLangToolchainInfo"},
		"INCOMPATIBLE_ENABLE_PROTO_TOOLCHAIN_RESOLUTION": starlark.Bool(strings.HasPrefix(a.bazelVersion, "9.")),
	})
	env["java_common"] = record("java_common", starlark.StringDict{
		"JavaRuntimeInfo": &provider{key: "JavaRuntimeInfo"},
		"internal_DO_NOT_USE": constantBuiltin("internal_DO_NOT_USE", record("java_internal", starlark.StringDict{
			"google_legacy_api_enabled": constantBuiltin("google_legacy_api_enabled", starlark.False),
		})),
	})
	env["struct"] = starlark.NewBuiltin("struct", starlarkstruct.Make)
	env["json"] = json.Module
	env["proto"] = protoModule
	env["rule"] = starlark.NewBuiltin("rule", p.defineRule)
	env["visibility"] = starlark.NewBuiltin("visibility", p.loadVisibility)
	// A .bzl can export helpers used by BUILD files alongside its extension.
	// Keep the predeclared names consistent when sharing compiled programs.
	env["tag_class"] = starlark.NewBuiltin("tag_class", tagClass)
	env["module_extension"] = starlark.NewBuiltin("module_extension", moduleExtension)
	env["repository_rule"] = starlark.NewBuiltin("repository_rule", (*resolver)(nil).repositoryRule("", p))
	env["transition"] = starlark.NewBuiltin("transition", defineTransition)
	env["analysis_test_transition"] = starlark.NewBuiltin("analysis_test_transition", analysisTestTransition)
	env["config"] = config
	env["configuration_field"] = starlark.NewBuiltin("configuration_field", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var fragment, name string
		if err := starlark.UnpackArgs("configuration_field", args, kwargs, "fragment", &fragment, "name", &name); err != nil {
			return nil, err
		}
		return starlarkstruct.FromKeywords(starlark.String("configuration_field"), kwargs), nil
	})
	env["attr"] = attributes
	env["provider"] = starlark.NewBuiltin("provider", defineProvider)
	env["depset"] = starlark.NewBuiltin("depset", newFileSet)
	env["DefaultInfo"] = defaultInfoBuiltin
	env["Label"] = starlark.NewBuiltin("Label", p.labelValue)
	env["cc_common"] = ccCommon
	env["apple_common"] = appleCommon7
	if strings.HasPrefix(a.bazelVersion, "9.") {
		env["apple_common"] = appleCommon9
	}
	env["platform_common"] = platformCommon
	env["config_common"] = configCommon
	p.env = env
	return p
}

// Bazel includes the defining module in a function's display name. Skylib
// uses this in assertion failures, which become part of the test executable.
func (p *loader) formatValue(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(args) == 1 && len(kwargs) == 0 {
		if f, ok := args[0].(*starlark.Function); ok {
			file := f.Position().Filename()
			if pkg, ok := p.a.modulePkgs[file]; ok {
				l := label{pkg, strings.TrimPrefix(file, pkg+"/")}
				return starlark.String("<function " + f.Name() + " from " + l.settingKey() + ">"), nil
			}
		}
	}
	return starlark.Universe[fn.Name()].(*starlark.Builtin).CallInternal(thread, args, kwargs)
}

// Read REPO.bazel before looking for BUILD files, including recursive
// discovery. A graph validator already has the recorded patterns and
// checks the REPO.bazel digest independently like other Starlark inputs.
func (a *analyzer) loadRepoDefaults(pkg string) error {
	if a.repoMetadata == nil {
		return nil
	}
	repo, _ := splitRepository(pkg)
	if _, ok := a.repoMetadata[repo]; ok {
		return nil
	}
	name := "REPO.bazel"
	if repo != "" {
		name = path.Join("external", repo, name)
	}
	var labels labelList
	data, err := a.graph.Repositories.readFile(name)
	switch {
	case os.IsNotExist(err):
		if r := a.graph.Repositories[repo]; r == nil || r.Root != "" {
			if a.graph.MissingFiles == nil {
				a.graph.MissingFiles = map[string]bool{}
			}
			a.graph.MissingFiles[name] = true
		}
	case err != nil:
		return err
	default:
		a.graph.Modules[name] = cache.Digest(data)
		var dirs stringList
		env := starlark.StringDict{
			"repo": starlark.NewBuiltin("repo", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
				for _, pair := range kwargs {
					switch pair[0] {
					case starlark.String("default_package_metadata"), starlark.String("default_applicable_licenses"):
						if err := labels.Unpack(pair[1]); err != nil {
							return nil, err
						}
					}
				}
				return starlark.None, nil
			}),
			"ignore_directories": starlark.NewBuiltin("ignore_directories", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
				if dirs != nil {
					return nil, fmt.Errorf("ignore_directories() can only be called once")
				}
				if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &dirs); err != nil {
					return nil, err
				}
				return starlark.None, nil
			}),
		}
		if _, err := starlark.ExecFile(&starlark.Thread{Name: name}, name, data, env); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if len(dirs) != 0 {
			a.graph.ignoreDirectories(repo, dirs)
		}
		for i, text := range labels {
			if !strings.HasPrefix(text, "@") && !strings.HasPrefix(text, "//") {
				labels[i] = "//:" + strings.TrimPrefix(text, ":")
			}
		}
	}
	a.repoMetadata[repo] = labels
	return nil
}

func (a *analyzer) evaluate(pkg, filename string, data []byte) (map[string]*rule, map[string]configCondition, error) {
	// A .bzl module defines one set of functions, rules and providers for
	// the whole build. Their declarations run in the calling BUILD thread.
	// Repository extensions get separate environments and load tracking.
	if a.buildModules == nil {
		a.buildModules = a.base.newLoader("")
	}
	repo, _ := splitRepository(pkg)
	p := &loader{a: a, pkg: pkg, env: a.buildModules.env, metadata: a.repoMetadata[repo],
		rules: make(map[string]*rule), conditions: make(map[string]configCondition)}
	thread := p.thread(filename, pkg)
	var err error
	// Most packages are evaluated once. Only retain compiled BUILD programs
	// when a transition starts evaluating other variants in this request.
	if a.prefix == "" && !bytes.Contains(data, []byte(".pop")) {
		_, err = starlark.ExecFile(thread, filename, data, p.env)
	} else {
		program, compileErr := p.program(filename, data)
		if compileErr != nil {
			return nil, nil, compileErr
		}
		var globals starlark.StringDict
		globals, err = program.Init(thread, p.env)
		globals.Freeze()
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", filename, err)
	}
	for len(p.pending) > 0 {
		pending := p.pending
		p.pending = nil
		for _, call := range pending {
			if _, err := starlark.Call(thread, call.fn, nil, call.kwargs); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", filename, err)
			}
		}
		if len(p.pending) == len(pending) {
			return nil, nil, fmt.Errorf("%s: %w in %s", filename, errForwardCondition, pending[0].fn.Name())
		}
	}
	a.files[pkg].features = p.features
	return p.rules, p.conditions, nil
}

// A nil source denotes a lazily loaded .bzl file. Only bytecode is shared
// across requests and between BUILD imports and repository extensions.
func (p *loader) program(name string, data []byte) (*starlark.Program, error) {
	if program := p.a.modules[name]; program != nil {
		return program, nil
	}
	var key string
	var local cache.Store
	if data == nil {
		var err error
		data, err = p.a.graph.Repositories.readFile(name)
		if err != nil {
			return nil, err
		}
		p.a.graph.Modules[name] = cache.Digest(data)
		// A watched lockfile change invalidates the graph, but not most
		// rule implementations. Keep large compiled modules local: bytecode
		// is trusted input to the interpreter, never an HTTP cache payload.
		if len(data) >= 16<<10 {
			local.Dir = path.Join(p.a.store.Dir, "starlark")
			key = cache.Key("bzl-v1", []any{starlark.CompilerVersion, name, p.a.graph.Modules[name], p.env.Keys()})
		}
	}
	var program *starlark.Program
	if key != "" {
		if code, ok := local.Get(key); ok {
			program, _ = starlark.CompiledProgram(bytes.NewReader(code))
		}
	}
	if program == nil {
		var err error
		program, err = compileStarlark(name, data, p.env.Has)
		if err != nil {
			return nil, err
		}
		if key != "" {
			_ = local.PutStream(key, nil, program.Write)
		}
	}
	if p.a.modules == nil {
		p.a.modules = make(map[string]*starlark.Program)
	}
	p.a.modules[name] = program
	return program, nil
}

// Bazel 7 strings can contain arbitrary bytes. Go Starlark only accepts
// high octal and hex escapes in byte literals. On that specific parse error,
// mask those escapes while parsing and decode the original literals as bytes,
// keeping their string type (including one-byte indexing) in the program.
func compileStarlark(name string, data []byte, has func(string) bool) (*starlark.Program, error) {
	// Bazel accepts dict.pop(key, default = value); Go Starlark requires
	// the second argument to be positional. Normalize only that call shape.
	if bytes.Contains(data, []byte(".pop")) {
		if file, err := syntax.Parse(name, data, 0); err == nil {
			normalizePop(file)
			return starlark.FileProgram(file, has)
		}
	}
	_, program, err := starlark.SourceProgram(name, data, has)
	if err == nil || !strings.Contains(err.Error(), "non-ASCII") {
		return program, err
	}
	high := regexp.MustCompile(`\\([23][0-7]{2}|x[89a-fA-F][0-9a-fA-F])`)
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")
	file, err := syntax.Parse(name, high.ReplaceAllString(src, `\000`), 0)
	if err != nil {
		return nil, err
	}
	lines := []int{0}
	for i, c := range src {
		if c == '\n' {
			lines = append(lines, i+1)
		}
	}
	syntax.Walk(file, func(n syntax.Node) bool {
		lit, ok := n.(*syntax.Literal)
		if !ok || err != nil || !strings.Contains(lit.Raw, `\000`) {
			return err == nil
		}
		start := lines[lit.TokenPos.Line-1]
		for col := int32(1); col < lit.TokenPos.Col; col++ {
			_, size := utf8.DecodeRuneInString(src[start:])
			start += size
		}
		raw := src[start : start+len(lit.Raw)]
		if raw == lit.Raw {
			return true
		}
		prefix := ""
		if lit.Token == syntax.STRING && !strings.HasPrefix(raw, "r") {
			prefix = "b"
		}
		var expr syntax.Expr
		expr, err = syntax.ParseExpr(name, prefix+raw, 0)
		if err == nil {
			lit.Raw, lit.Value = raw, expr.(*syntax.Literal).Value
		}
		return err == nil
	})
	if err != nil {
		return nil, err
	}
	normalizePop(file)
	return starlark.FileProgram(file, has)
}

func normalizePop(file *syntax.File) {
	syntax.Walk(file, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if ok && len(call.Args) == 2 {
			fn, method := call.Fn.(*syntax.DotExpr)
			arg, named := call.Args[1].(*syntax.BinaryExpr)
			if method && fn.Name.Name == "pop" && named && arg.Op == syntax.EQ {
				if id, ok := arg.X.(*syntax.Ident); ok && id.Name == "default" {
					call.Args[1] = arg.Y
				}
			}
		}
		return true
	})
}

func (a *analyzer) thread(name string) *starlark.Thread {
	thread := &starlark.Thread{Name: name}
	thread.SetLocal("analyzer", a)
	return thread
}

// A nested load or repository callback can wrap several EvalErrors. Keep
// the target chain and report the innermost Starlark expression, skipping
// synthetic frames for builtins such as fail().
func starlarkLocation(err error) error {
	var site starlark.CallFrame
	var eval *starlark.EvalError
	for cause := err; errors.As(cause, &eval); cause = eval.Unwrap() {
		for _, frame := range eval.CallStack {
			if frame.Pos.Line > 0 {
				site = frame
			}
		}
	}
	if site.Pos.Line == 0 {
		return err
	}
	return fmt.Errorf("%w (at %s in %s)", err, site.Pos, site.Name)
}

func (p *loader) thread(filename, pkg string) *starlark.Thread {
	// A module under //pkg:sub/file.bzl still resolves :other.bzl in //pkg.
	thread := p.a.thread(filename)
	modules := p
	if p.modules == nil {
		modules = p.a.buildModules
	}
	thread.Load = func(_ *starlark.Thread, text string) (starlark.StringDict, error) {
		return modules.load(pkg, text)
	}
	thread.SetLocal("loader", p)
	thread.SetLocal("package", pkg)
	return thread
}

func (p *loader) loadVisibility(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value
	if err := starlark.UnpackArgs("visibility", args, kwargs, "value", &value); err != nil {
		return nil, err
	}
	if _, ok := p.a.modulePkgs[thread.Name]; !ok || p.loadAccess[thread.Name] != nil {
		return nil, fmt.Errorf("visibility may only be declared once in a .bzl file")
	}
	var specs stringList
	if s, ok := starlark.AsString(value); ok {
		specs = stringList{s}
	} else if err := specs.Unpack(value); err != nil {
		return nil, err
	}
	if p.loadAccess == nil {
		p.loadAccess = make(map[string]*rule)
	}
	p.loadAccess[thread.Name] = &rule{packages: specs}
	return starlark.None, nil
}

func (p *loader) checkLoad(name, parent string) error {
	access := p.loadAccess[name]
	if access == nil || parent == p.a.modulePkgs[name] || slices.Contains(access.packages, "public") {
		return nil
	}
	if !access.matchesPackage(p.a.modulePkgs[name], parent) {
		return fmt.Errorf("%s is not visible to //%s", name, parent)
	}
	return nil
}

func (p *loader) load(parent, text string) (starlark.StringDict, error) {
	if text == "@bazel_tools//tools/build_defs/repo:http.bzl" {
		if p.httpRules != nil {
			return p.httpRules, nil
		}
		// A shared .bzl library can import repository helpers for its
		// setup macros. Only extensions may invoke them in module mode.
		repoOnly := func(_ *starlark.Thread, fn *starlark.Builtin, _ starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
			return nil, fmt.Errorf("%s cannot be called from a BUILD file", fn.Name())
		}
		return httpRules(repoOnly, repoOnly), nil
	}
	l, err := p.a.parseLabel(parent, text)
	if err != nil {
		return nil, err
	}
	name := path.Join(l.pkg, l.name)
	if !strings.HasSuffix(name, ".bzl") {
		return nil, fmt.Errorf("expected .bzl module: %s", name)
	}
	if p.httpRules != nil {
		// The same set of loaded modules may be wired differently by
		// repository aliases. Include the order of resolved load edges.
		p.repoLabels = append(p.repoLabels, l.String())
	}
	// A file path can also be spelled with the colon above or below its
	// package boundary. Only the original label has passed both checks.
	if globals, ok := p.modules[name]; ok && p.a.modulePkgs[name] == l.pkg {
		if globals == nil {
			return nil, fmt.Errorf("load cycle at %s", name)
		}
		return globals, p.checkLoad(name, parent)
	}
	if err := p.a.checkBoundary(l); err != nil {
		return nil, err
	}
	f, err := p.a.lookup(l.pkg)
	if err != nil {
		return nil, err
	}
	if f.name == "" {
		return nil, fmt.Errorf("module outside package: %s", name)
	}
	p.a.graph.Packages[l.pkg] = f.digest
	program, err := p.program(name, nil)
	if err != nil {
		return nil, err
	}
	p.modules[name] = nil
	if p.a.modulePkgs == nil {
		p.a.modulePkgs = make(map[string]string)
	}
	p.a.modulePkgs[name] = l.pkg
	globals, err := program.Init(p.thread(name, l.pkg), p.env)
	if err != nil {
		delete(p.modules, name)
		delete(p.loadAccess, name)
		return nil, err
	}
	if p.httpRules != nil && name == "external/bazel_tools/tools/build_defs/repo/utils.bzl" {
		// Like http_file and http_archive, these helpers operate against
		// the offline distdir. Never consult host credentials for a pin.
		for _, key := range []string{"read_netrc", "read_user_netrc", "get_auth"} {
			if globals[key] != nil {
				globals[key] = starlark.NewBuiltin(key, offlineAuth)
			}
		}
	}
	for _, symbol := range globals.Keys() {
		if fn, ok := globals[symbol].(*starlark.Builtin); ok && p.schemas[fn] != nil && p.ruleNames[fn] == "" {
			if p.ruleNames == nil {
				p.ruleNames = make(map[*starlark.Builtin]string)
			}
			p.ruleNames[fn] = symbol
		}
		if provider, ok := globals[symbol].(*provider); ok && provider.key == "" {
			provider.key = name + "%" + symbol
		}
		if def, ok := globals[symbol].(*aspect); ok && def.key == "" {
			def.key = name + "%" + symbol
		}
		if def, ok := globals[symbol].(*subrule); ok && def.name == "" {
			def.name = symbol
		}
	}
	globals.Freeze()
	p.modules[name] = globals
	return globals, p.checkLoad(name, parent)
}

type unsupportedDeclaration struct{ rule *rule }

func (e unsupportedDeclaration) Error() string { return e.rule.kind + " is unsupported" }

// Toolchain registration packages often contain the implementations for
// every platform. Only the selected implementation needs to be analyzed.
func (p *loader) unsupportedRule(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	p, err := buildCaller(thread, fn)
	if err != nil {
		return nil, err
	}
	if len(args) != 0 {
		return nil, fmt.Errorf("%s requires named arguments", fn.Name())
	}
	r := &rule{kind: fn.Name()}
	r.selectErr = unsupportedDeclaration{r}
	return p.indexRule(r, kwargs)
}

// Only the package index is needed for a failed or deferred declaration.
func (p *loader) indexRule(r *rule, kwargs []starlark.Tuple) (starlark.Value, error) {
	for _, pair := range kwargs {
		switch pair[0] {
		case starlark.String("name"):
			r.name, _ = starlark.AsString(pair[1])
		case starlark.String("visibility"):
			r.visibility.Unpack(pair[1])
		case starlark.String("tags"):
			r.tags.Unpack(pair[1])
		case starlark.String("outs"):
			if r.pendingSelect != nil && r.kind == "genrule" {
				if err := r.outs.Unpack(pair[1]); err != nil {
					return nil, err
				}
			}
		}
	}
	if r.visibility == nil {
		r.visibility = p.visibility
	}
	return p.addRule(r)
}

func (p *loader) addRule(r *rule) (starlark.Value, error) {
	if err := p.add(r.name, r); err != nil {
		return nil, err
	}
	for _, out := range r.outs {
		if err := p.add(out, r); err != nil {
			return nil, err
		}
	}
	return starlark.None, nil
}

func buildCaller(thread *starlark.Thread, fn *starlark.Builtin) (*loader, error) {
	p, _ := thread.Local("loader").(*loader)
	if p == nil || p == p.a.buildModules {
		return nil, fmt.Errorf("%s() can only be used while evaluating a BUILD file or macro", fn.Name())
	}
	return p, nil
}

func (p *loader) declare(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	p, err := buildCaller(thread, fn)
	if err != nil {
		return nil, err
	}
	if len(args) != 0 {
		return nil, fmt.Errorf("%s requires named arguments", fn.Name())
	}
	r := &rule{kind: fn.Name()}
	for _, pair := range kwargs {
		if expr, ok := pair[1].(*selectExpr); ok {
			value, err := expr.resolve(p)
			if errors.Is(err, errPendingFlag) {
				// Resolving a feature flag can require other targets in this
				// package. Index the rule and its outputs now, then unpack
				// the remaining attributes when the target is requested.
				pending := kwargs
				r.pendingSelect = &pending
				r.metadata = p.metadataEdge(p.metadata)
				return p.indexRule(r, kwargs)
			}
			if errors.Is(err, errNoMatch) || errors.Is(err, errFeatureFlag) {
				// A dependency in this package may only be reachable through
				// a transition. Report the failure only if this variant is used.
				r.selectErr = err
				continue
			}
			if err != nil {
				return p.deferRule(fn, kwargs, err)
			}
			pair[1] = value
		}
	}
	if r.selectErr != nil {
		return p.indexRule(r, kwargs)
	}
	if err := p.unpackNative(r, kwargs); err != nil {
		return nil, err
	}
	return p.addRule(r)
}

func (p *loader) unpackNative(r *rule, kwargs []starlark.Tuple) error {
	kind := r.kind
	var bash, bat, size, timeout, deprecation string
	var testonly, bindir, linkshared, neverlink, properties, resourcePrefix starlark.Value
	var useTargetPlatform bool
	var features stringList
	params := []any{"name", &r.name}
	switch r.kind {
	case "platform":
		r.platform = new(platformAttrs)
		params = append(params, "constraint_values?", &r.platform.values, "parents?", &r.platform.parents)
	case "starlark_doc_extract":
		var deps, symbols stringList
		params = append(params, "src", &r.actual, "deps?", &deps, "symbol_names?", &symbols)
		r.selectErr = fmt.Errorf("%s is unsupported", r.kind)
	case "constraint_value":
		params = append(params, "constraint_setting", (*labelText)(&r.actual))
	case "constraint_setting":
		params = append(params, "default_constraint_value?", (*labelText)(&r.actual))
	case "toolchain_type":
		params = append(params, "no_match_error?", &r.message)
	case "toolchain":
		params = append(params, "toolchain", (*labelText)(&r.actual), "toolchain_type", (*labelText)(&r.toolchainType),
			"target_settings?", (*labelList)(&r.targetSettings), "use_target_platform_constraints?", &useTargetPlatform,
			"exec_compatible_with?", (*labelList)(&r.execConstraints))
	case "genrule":
		params = append(params, "toolchains?", (*labelList)(&r.templateDeps))
		params = append(params, "outs", &r.outs, "cmd?", &r.cmd, "cmd_bash?", &bash, "cmd_bat?", &bat, "tools?", (*labelList)(&r.tools), "executable?", &r.executable, "message?", &r.message, "output_to_bindir?", &bindir)
	case "filegroup":
		params = append(params, "output_group?", &r.outputGroup)
	case "alias":
		params = append(params, "actual", (*labelText)(&r.actual))
	case "label_flag", "label_setting":
		// Forward the chosen target's providers like an alias, but retain
		// the declared default for transitions that reset this setting.
		r.kind = "alias"
		r.labelDefault = new(labelText)
		params = append(params, "build_setting_default", r.labelDefault)
	case "config_feature_flag":
		r.flag = new(featureFlag)
		params = append(params, "allowed_values", &r.flag.allowed, "default_value?", &r.flag.value)
	case "test_suite":
		params = append(params, "tests?", &r.tests)
	case "package_group":
		params = append(params, "packages?", &r.packages)
	case "proto_library", "cc_proto_library", "proto_lang_toolchain":
		r.proto = &protoAttrs{strip: "/"}
		switch r.kind {
		case "proto_library":
			params = append(params, "deps?", &r.proto.deps, "exports?", &r.proto.exports,
				"import_prefix?", &r.proto.prefix, "strip_import_prefix?", &r.proto.strip)
		case "cc_proto_library":
			params = append(params, "deps", &r.proto.deps)
		case "proto_lang_toolchain":
			params = append(params, "command_line", &r.cmd, "runtime?", &r.actual, "blacklisted_protos?", &r.proto.deps)
			r.selectErr = fmt.Errorf("only the pinned C++ proto toolchain is supported")
		}
	case "java_proto_library", "java_lite_proto_library":
		var deps stringList
		params = append(params, "deps?", &deps)
		r.selectErr = fmt.Errorf("%s is unsupported", r.kind)
	case "java_binary", "java_library", "java_test", "java_plugin", "java_import":
		j := &javaAttrs{runner: r.kind == "java_test"}
		r.java = j
		params = append(params, "deps?", &j.deps, "runtime_deps?", &j.runtime)
		if r.kind == "java_import" {
			var srcjar string
			params = append(params, "jars", &r.srcs, "srcjar?", &srcjar, "neverlink?", &neverlink)
		} else {
			params = append(params, "javacopts?", &j.opts, "plugins?", &j.plugins)
			params = append(params, "resources?", &j.resources, "resource_strip_prefix?", &resourcePrefix)
		}
		switch r.kind {
		case "java_test", "java_binary":
			params = append(params, "main_class?", &r.main, "jvm_flags?", &j.flags, "use_testrunner?", &j.runner)
			if r.kind == "java_test" {
				params = append(params, "test_class?", &j.testClass)
			}
		case "java_library", "java_import":
			params = append(params, "exports?", &j.exports, "exported_plugins?", &j.exportedPlugins)
		case "java_plugin":
			params = append(params, "processor_class", &j.processor)
		}
	case "sh_library", "sh_binary", "sh_test", "py_library", "py_binary", "py_test":
		params = append(params, "deps?", &r.runtimeDeps)
		if r.kind == "py_binary" || r.kind == "py_test" {
			params = append(params, "main?", &r.main)
		}
	case "cc_library", "cc_binary", "cc_test":
		if r.kind == "cc_binary" {
			params = append(params, "linkshared?", &linkshared)
		}
		r.cc = new(ccAttrs)
		params = append(params, "toolchains?", (*labelList)(&r.templateDeps))
		params = append(params, r.cc.params()...)
	}
	if r.kind != "alias" && r.kind != "test_suite" && r.kind != "java_import" && r.kind != "cc_proto_library" {
		params = append(params, "srcs?", (*labelList)(&r.srcs))
	}
	if r.isTest() {
		var flaky starlark.Value
		var env *starlark.Dict
		params = append(params, "size?", &size, "timeout?", &timeout, "flaky?", &flaky, "env?", &env)
		if r.kind != "test_suite" {
			params = append(params, "shard_count?", &r.shardCount)
		}
	}
	if r.kind == "sh_binary" || r.kind == "py_binary" || r.kind == "cc_binary" || r.kind == "java_binary" || strings.HasSuffix(r.kind, "_test") {
		params = append(params, "args?", &r.args)
	}
	params = append(params, "visibility??", (*labelList)(&r.visibility), "tags??", &r.tags, "data??", (*labelList)(&r.data), "testonly??", &testonly, "features??", &features)
	params = append(params, "exec_properties?", &properties, "deprecation?", &deprecation)
	params = append(params, "target_compatible_with?", (*labelList)(&r.targetConstraints))
	metadata := p.metadata
	params = append(params, "applicable_licenses??", &metadata, "package_metadata??", &metadata)
	if err := starlark.UnpackArgs(kind, nil, omitNone(kwargs), params...); err != nil {
		return err
	}
	r.metadata = p.metadataEdge(metadata)
	if useTargetPlatform {
		if len(r.execConstraints)+len(r.targetConstraints) > 0 {
			return fmt.Errorf("%s: use_target_platform_constraints conflicts with explicit constraints", r.name)
		}
		// The default target already matches the local execution platform.
		// After a transition every target constraint must also hold on it.
		for _, value := range p.a.platform {
			r.execConstraints = append(r.execConstraints, labelValue{value}.String())
		}
	}
	if r.flag != nil {
		r.selectErr = r.flag.validate()
	}
	if r.labelDefault != nil {
		r.actual = string(*r.labelDefault)
		if target, ok := p.a.settings[(label{p.pkg, r.name}).settingKey()].(labelValue); ok {
			r.actual = target.String()
		}
	}
	if properties != nil {
		if _, err := stringDictAttr("exec_properties", "string_dict", properties); err != nil {
			return err
		}
	}
	requests, err := parseFeatures(features)
	if err != nil {
		return err
	}
	if r.cc != nil {
		r.cc.features = requests
	}
	if linkshared != nil && linkshared.Truth() {
		r.selectErr = fmt.Errorf("linkshared is unsupported")
	}
	if neverlink != nil {
		r.java.neverlink = bool(neverlink.Truth())
	}
	if resourcePrefix != nil {
		prefix, ok := starlark.AsString(resourcePrefix)
		if !ok {
			return fmt.Errorf("resource_strip_prefix: expected string, got %s", resourcePrefix.Type())
		}
		r.java.strip = &prefix
	}
	if r.visibility == nil {
		r.visibility = p.visibility
	}
	if r.kind == "genrule" {
		if bash != "" {
			r.cmd = bash
		}
		if len(r.outs) == 0 || r.cmd == "" || (r.executable && len(r.outs) != 1) {
			return fmt.Errorf("invalid genrule %s: check cmd and outs", r.name)
		}
	}
	return nil
}

func (p *loader) add(name string, r *rule) error {
	if !validTargetName(name) || p.rules[name] != nil {
		return fmt.Errorf("invalid or duplicate target %q", name)
	}
	p.rules[name] = r
	return nil
}

// Skylib's config_setting_group macro lowers OR/AND to chains of aliases.
// Follow the chosen branch, including aliases in other packages.
func (p *loader) condition(l label) (bool, error) {
	return p.matchCondition(l, false)
}

// The labels in config_setting and target_compatible_with can point to
// aliases (rules_go's //go/toolchain:amd64 forwards to @platforms//cpu:x86_64).
// Resolve them in the declaring package, only when the condition is used.
func (p *loader) matchConstraints(values []string) (bool, error) {
	for _, text := range values {
		if p.a.platform == nil && platformMatches(text) {
			continue
		}
		l, err := p.a.parseLabelMode(p.pkg, text, true)
		if err != nil {
			return false, err
		}
		if p.a.targetHas(l) {
			continue
		}
		if match, err := p.matchCondition(l, true); err != nil || !match {
			return false, err
		}
	}
	return true, nil
}

func (p *loader) matchCondition(l label, constraintOnly bool) (bool, error) {
	var seen map[label]bool
	for {
		if strings.HasPrefix(constraintLabel(l).pkg, "external/platforms/") {
			return p.a.targetHas(l), nil
		}
		conditions, rules := p.conditions, p.rules
		// A check outside BUILD evaluation (e.g. on the host platform)
		// has no in-progress declarations. Load even a same-package alias.
		if l.pkg != p.pkg || rules == nil {
			f, err := p.a.load(l.pkg)
			if err != nil {
				return false, err
			}
			conditions, rules = f.conditions, f.rules
		}
		if condition, ok := conditions[l.name]; ok {
			if constraintOnly {
				return false, fmt.Errorf("%s is not a constraint value", l)
			}
			if p.transitionOutputs != nil {
				for _, key := range condition.options {
					if p.transitionOutputs[key] {
						return false, errTransitionSelect
					}
				}
				for _, flag := range condition.flags {
					key, err := p.a.parseLabel(l.pkg, flag.key)
					if err != nil {
						return false, err
					}
					if p.transitionOutputs[key.settingKey()] {
						// Label flags forward the selected target as an alias.
						// Bazel still exposes these selects to the transition.
						defs := rules
						if key.pkg != l.pkg {
							f, err := p.a.load(key.pkg)
							if err != nil {
								return false, err
							}
							defs = f.rules
						}
						if def := defs[key.name]; def == nil || def.labelDefault == nil {
							return false, errTransitionSelect
						}
					}
				}
			}
			// A toolchain package may load conditions that in turn refer
			// to its flags. Look up defaults only for consumed conditions,
			// in the package that declared the config_setting.
			if (len(condition.flags) != 0 || len(condition.constraints) != 0) && condition.match && !condition.resolved {
				owner := loader{a: p.a, pkg: l.pkg, rules: rules, conditions: conditions, configured: p.configured}
				match, err := owner.matchConstraints(condition.constraints)
				if err != nil {
					return false, fmt.Errorf("%s: %w", l, err)
				}
				if !match {
					condition.match = false
					conditions[l.name] = condition
					return false, nil
				}
				for _, flag := range condition.flags {
					v, err := owner.flagValue(flag)
					if err != nil {
						return false, fmt.Errorf("%s: %w", l, err)
					}
					match, err := owner.matchSetting(v, flag.value)
					if err != nil {
						return false, fmt.Errorf("%s: %w", flag.key, err)
					}
					condition.match = condition.match && match
				}
				condition.resolved = true
				conditions[l.name] = condition
			}
			return condition.match, condition.err
		}
		r := rules[l.name]
		if r == nil && l.pkg == p.pkg {
			return false, fmt.Errorf("%w %s", errForwardCondition, l)
		}
		if r != nil && r.kind == "constraint_value" {
			info, err := p.constraintValue(l, r)
			if err != nil {
				return false, err
			}
			return p.a.matchesConstraint(info), nil
		}
		if r == nil || r.kind != "alias" || seen[l] {
			return false, fmt.Errorf("unknown or cyclic select condition %s", l)
		}
		if seen == nil {
			seen = map[label]bool{}
		}
		seen[l] = true
		if r.pendingSelect != nil && !p.configured {
			return false, errPendingFlag
		}
		if err := p.a.resolvePending(l.pkg, r); err != nil {
			return false, err
		}
		next, err := p.a.parseLabel(l.pkg, r.actual)
		if err != nil {
			return false, err
		}
		l = next
	}
}

// A .bzl file may export a select whose conditions are defined later, by
// the consuming BUILD file. Preserve concatenation until the rule uses it.
type selectExpr struct {
	*starlarkstruct.Struct
	op          syntax.Token
	choices     *starlark.Dict
	message     string
	left, right starlark.Value
}

func (*selectExpr) Type() string { return "select" }

func (e *selectExpr) Binary(op syntax.Token, other starlark.Value, side starlark.Side) (starlark.Value, error) {
	if op != syntax.PLUS && op != syntax.PIPE {
		return nil, nil
	}
	out := &selectExpr{Struct: record("select", nil), op: op, left: e, right: other}
	if side == starlark.Right {
		out.left, out.right = out.right, out.left
	}
	return out, nil
}

func (e *selectExpr) resolve(p *loader) (starlark.Value, error) {
	if e.choices != nil {
		return p.choose(e.choices, e.message)
	}
	values := [2]starlark.Value{e.left, e.right}
	for i, v := range values {
		if expr, ok := v.(*selectExpr); ok {
			value, err := expr.resolve(p)
			if err != nil {
				return nil, err
			}
			values[i] = value
		}
	}
	return starlark.Binary(e.op, values[0], values[1])
}

func (p *loader) builtin(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if fn.Name() != "select" {
		var err error
		if p, err = buildCaller(thread, fn); err != nil {
			return nil, err
		}
	}
	unpack := func(params ...any) error { return starlark.UnpackArgs(fn.Name(), args, kwargs, params...) }
	switch fn.Name() {
	case "package":
		var testonly starlark.Value
		var features stringList
		if err := unpack("default_visibility?", (*labelList)(&p.visibility), "default_testonly?", &testonly, "default_applicable_licenses?", &p.metadata, "default_package_metadata?", &p.metadata, "features?", &features); err != nil {
			return nil, err
		}
		requests, err := parseFeatures(features)
		p.features = requests
		return starlark.None, err
	case "package_name":
		_, pkg := splitRepository(p.pkg)
		return starlark.String(pkg), unpack()
	case "package_relative_label":
		var value starlark.Value
		if err := unpack("input", &value); err != nil {
			return nil, err
		}
		if l, ok := value.(labelValue); ok {
			return l, nil
		}
		text, ok := starlark.AsString(value)
		if !ok {
			return nil, fmt.Errorf("expected a string or Label")
		}
		l, err := p.a.parseLabelMode(p.pkg, text, true)
		return labelValue{l}, err
	case "module_name", "module_version":
		if err := unpack(); err != nil {
			return nil, err
		}
		resolver, err := p.a.resolver()
		if err != nil {
			return nil, err
		}
		repo, _ := splitRepository(p.pkg)
		for i, m := range resolver.modules {
			if i == 0 && repo == "" || i != 0 && resolver.moduleRepo(m.name) == repo {
				if fn.Name() == "module_name" {
					return starlark.String(m.name), nil
				}
				return starlark.String(m.version), nil
			}
		}
		return starlark.None, nil
	case "repo_name", "repository_name":
		repo, _ := splitRepository(p.pkg)
		if fn.Name() == "repository_name" {
			repo = "@" + repo
		}
		return starlark.String(repo), unpack()
	case "licenses":
		var list stringList
		return starlark.None, unpack("licenses", &list)
	case "exports_files":
		var files, vis, licenses stringList
		if err := unpack("srcs", &files, "visibility?", (*labelList)(&vis), "licenses?", &licenses); err != nil {
			return nil, err
		}
		if vis == nil {
			vis = stringList{"//visibility:public"}
		}
		for _, name := range files {
			if err := p.add(name, &rule{name: name, kind: "source", visibility: vis}); err != nil {
				return nil, err
			}
		}
	case "config_setting":
		var name, deprecation string
		var values, flags, defines *starlark.Dict
		var constraints, visibility labelList
		var tags stringList
		if err := unpack("name", &name, "values?", &values, "constraint_values?", &constraints, "flag_values?", &flags, "define_values?", &defines, "visibility?", &visibility, "tags?", &tags, "deprecation?", &deprecation); err != nil {
			return nil, err
		}
		// No --define values are set in the default configuration.
		match := defines == nil || defines.Len() == 0
		var tests []flagMatch
		var options []string
		for _, dict := range []*starlark.Dict{values, flags} {
			if dict == nil {
				continue
			}
			for _, item := range dict.Items() {
				key, ok := starlark.AsString(item[0])
				if !ok && dict == flags {
					l, valid := item[0].(labelValue)
					if !valid {
						return nil, fmt.Errorf("%s: invalid flag label %s", name, item[0])
					}
					key = l.String()
				}
				value, _ := starlark.AsString(item[1])
				if dict == values {
					options = append(options, "//command_line_option:"+key)
				}
				switch key {
				case "cpu":
					match = match && value == p.a.cpu()
				case "host_cpu":
					match = match && value == "k8"
				case "compiler", "@bazel_tools//tools/cpp:compiler":
					match = match && value == "gcc"
				case "compilation_mode":
					match = match && value == p.a.opts.Mode
				case "strip":
					strip := "sometimes"
					if p.a.isExec() {
						strip = "always"
					}
					match = match && value == strip
				case "force_pic", "stamp", "collect_code_coverage", "experimental_proto_descriptor_sets_include_source_info":
					match = match && (value == "0" || value == "false")
				case "strict_proto_deps":
					match = match && value == "error"
				case "strict_public_imports":
					match = match && value == "off"
				case "enable_runfiles":
					match = match && value == "auto"
				case "define":
					match = false // no --define values in the default configuration
				default:
					if dict != flags {
						p.conditions[name] = configCondition{err: fmt.Errorf("%w: unsupported configuration %q", errFeatureFlag, key)}
						return starlark.None, nil
					}
					tests = append(tests, flagMatch{key, value})
				}
			}
		}
		p.conditions[name] = configCondition{match: match, flags: tests, constraints: constraints, options: options}
	case "select":
		var choices *starlark.Dict
		var msg string
		if err := unpack("choices", &choices, "no_match_error?", &msg); err != nil {
			return nil, err
		}
		// Keep selects symbolic: incoming rule transitions and their
		// implementations may evaluate them in different configurations.
		return &selectExpr{Struct: record("select", nil), choices: choices, message: msg}, nil
	case "glob", "subpackages":
		g := globRecord{Pkg: p.pkg, Subpackages: fn.Name() == "subpackages"}
		if g.Subpackages && len(args) != 0 {
			return nil, fmt.Errorf("subpackages requires named arguments")
		}
		allowEmpty := true
		excludeDirs := 1
		params := []any{"include", &g.Include, "exclude?", &g.Exclude}
		if !g.Subpackages {
			params = append(params, "exclude_directories?", &excludeDirs)
		}
		if err := unpack(append(params, "allow_empty?", &allowEmpty)...); err != nil {
			return nil, err
		}
		if excludeDirs != 1 && excludeDirs != 0 {
			return nil, fmt.Errorf("exclude_directories must be 0 or 1")
		}
		g.Directories = excludeDirs == 0
		// Transitions evaluate a BUILD file in multiple configurations,
		// but directory membership and package boundaries are shared.
		key := cache.Key("glob-pattern", g)
		files, ok := p.a.globResults[key]
		if !ok {
			var err error
			files, err = p.a.loadGlob(g, key)
			if err != nil {
				return nil, err
			}
			if p.a.globResults == nil {
				p.a.globResults = make(map[string]stringList)
			}
			p.a.globResults[key] = files
			g.Digest = cache.Key("glob", files)
			p.a.graph.Globs = append(p.a.graph.Globs, g)
		}
		if len(files) == 0 && !allowEmpty {
			return nil, fmt.Errorf("empty %s %v", fn.Name(), g.Include)
		}
		return files.list(), nil // each caller owns a mutable list
	}
	return starlark.None, nil
}

func (p *loader) choose(choices *starlark.Dict, msg string) (starlark.Value, error) {
	var fallback, selected starlark.Value
	for _, item := range choices.Items() {
		key, ok := starlark.AsString(item[0])
		resolved, isLabel := item[0].(labelValue)
		if !ok && !isLabel {
			return nil, fmt.Errorf("invalid select key")
		}
		if key == "//conditions:default" {
			fallback = item[1]
			continue
		}
		var match bool
		if strings.HasPrefix(key, "@platforms//") {
			match = p.a.targetMatches(p.pkg, key)
		} else {
			l := resolved.label
			var err error
			if !isLabel {
				l, err = p.a.parseLabel(p.pkg, key)
				if err != nil {
					return nil, err
				}
			}
			match, err = p.condition(l)
			if err != nil {
				return nil, err
			}
		}
		if match {
			if selected != nil {
				return nil, fmt.Errorf("ambiguous select")
			}
			selected = item[1]
		}
	}
	if selected != nil {
		return selected, nil
	}
	if fallback == nil {
		return nil, fmt.Errorf("%w: %s", errNoMatch, msg)
	}
	return fallback, nil
}

func platformMatches(key string) bool {
	if rest, ok := strings.CutPrefix(key, "@@platforms+//"); ok {
		key = "@platforms//" + rest
	} else if rest, ok := strings.CutPrefix(key, "@@platforms~//"); ok {
		key = "@platforms//" + rest
	} else if strings.HasPrefix(key, "@@platforms//") {
		key = key[1:]
	}
	return key == "@platforms//os:linux" || key == "@platforms//cpu:x86_64"
}

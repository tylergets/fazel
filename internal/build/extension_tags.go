package build

import (
	"fmt"
	"path"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

func tagClass(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	attrs := starlark.NewDict(0)
	var doc string
	if err := starlark.UnpackArgs("tag_class", args, kwargs, "attrs?", &attrs, "doc?", &doc); err != nil {
		return nil, err
	}
	return record("tag_class", starlark.StringDict{"attrs": attrs}), nil
}

// Match apparent names through each module's own repo mapping. Do not
// fetch any other extensions (or the archives containing their .bzl files).
func (m *module) usesFile(repo, file string, want label) bool {
	if raw, ok := strings.CutPrefix(file, "@"); ok {
		alias, rest, ok := strings.Cut(raw, "//")
		imp, found := m.imports[alias]
		if !ok || !found || imp.ext != nil {
			return false
		}
		repo, file = imp.name, "//"+rest
	}
	l, err := parseLabel("", file)
	if repo != "" {
		l.pkg = path.Join("external", repo, l.pkg)
	}
	return err == nil && l == want
}

func (r *resolver) extensionModules(file label, symbol string, classes *starlark.Dict) (starlark.StringDict, error) {
	schemas := map[string]*starlark.Dict{}
	for _, pair := range classes.Items() {
		name, ok := starlark.AsString(pair[0])
		class, valid := pair[1].(*starlarkstruct.Struct)
		if !ok || !valid || class.Constructor() != starlark.String("tag_class") {
			return nil, fmt.Errorf("invalid tag class %s", pair[0])
		}
		attrs, _ := class.Attr("attrs")
		schemas[name] = attrs.(*starlark.Dict)
	}
	var modules []starlark.Value
	// Equal tags can be supplied by different use_extension calls. Keep
	// provenance by identity, outside the attributes visible to Starlark.
	dev := make(map[*starlarkstruct.Struct]bool)
	rootNonDev := false
	for i, m := range r.modules {
		repo := ""
		if i != 0 {
			repo = r.moduleRepo(m.name)
		}
		var tags starlark.StringDict
		for _, use := range m.uses {
			if use.symbol != symbol || !m.usesFile(repo, use.file, file) {
				continue
			}
			if i == 0 && !use.dev {
				rootNonDev = true
			}
			if tags == nil {
				tags = starlark.StringDict{}
				for k := range schemas {
					tags[k] = starlark.NewList(nil)
				}
			}
			pkg := ""
			if repo != "" {
				pkg = "external/" + repo
			}
			for _, tag := range use.tags {
				if schemas[tag.name] == nil {
					return nil, fmt.Errorf("%s: unknown tag %s.%s", m.name, symbol, tag.name)
				}
				values, err := r.repoAttributes(pkg, tag.name, schemas[tag.name], tag.args, tag.kwargs, "")
				if err != nil {
					return nil, fmt.Errorf("%s: %w", m.name, err)
				}
				value := record(tag.name, values)
				dev[value] = use.dev
				if err := tags[tag.name].(*starlark.List).Append(value); err != nil {
					return nil, err
				}
			}
		}
		if tags != nil {
			modules = append(modules, record("bazel_module", starlark.StringDict{
				"name": starlark.String(m.name), "version": starlark.String(m.version),
				"is_root": starlark.Bool(i == 0), "tags": record("tags", tags),
			}))
		}
	}
	list := starlark.NewList(modules)
	list.Freeze()
	return starlark.StringDict{
		"modules":                            list,
		"root_module_has_non_dev_dependency": starlark.Bool(rootNonDev),
		"is_dev_dependency": starlark.NewBuiltin("is_dev_dependency", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var tag *starlarkstruct.Struct
			if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "tag", &tag); err != nil {
				return nil, err
			}
			isDev, ok := dev[tag]
			if !ok {
				return nil, fmt.Errorf("is_dev_dependency: expected a module extension tag")
			}
			return starlark.Bool(isDev), nil
		}),
	}, nil
}

func (r *resolver) repoAttributes(pkg, fn string, schema *starlark.Dict, args starlark.Tuple, kwargs []starlark.Tuple, prefix string) (starlark.StringDict, error) {
	if len(args) != 0 {
		return nil, fmt.Errorf("%s requires named arguments", fn)
	}
	values := starlark.StringDict{}
	for _, pair := range kwargs {
		k, _ := starlark.AsString(pair[0])
		if _, found, _ := schema.Get(pair[0]); !found && !(prefix != "" && k == "name") {
			return nil, fmt.Errorf("%s: unknown attribute %s", fn, k)
		}
		values[k] = pair[1]
	}
	for _, pair := range schema.Items() {
		k, ok := starlark.AsString(pair[0])
		attr, valid := pair[1].(*starlarkstruct.Struct)
		if !ok || !valid || attr.Constructor() != starlark.String("attribute") {
			return nil, fmt.Errorf("%s: invalid attribute %s", fn, pair[0])
		}
		from, siblings := pkg, prefix
		supplied := values[k] != nil && values[k] != starlark.None
		if !supplied {
			siblings = ""
			required, _ := attr.Attr("mandatory")
			if required.Truth() {
				return nil, fmt.Errorf("%s: missing attribute %s", fn, k)
			}
			values[k], _ = attr.Attr("default")
			if origin, _ := attr.Attr("default_package"); origin != nil {
				from, _ = starlark.AsString(origin)
			}
		}
		value, err := r.a.typedAttributeWithSiblings(from, fn, k, attr, values[k], siblings, supplied)
		if err != nil {
			return nil, err
		}
		values[k] = value
	}
	return values, nil
}

// Tags, repository rules and symbolic macros all coerce label strings at
// their call site, except for defaults relative to the attribute declaration.
func (a *analyzer) typedAttribute(from, fn, k string, attr *starlarkstruct.Struct, value starlark.Value) (starlark.Value, error) {
	return a.typedAttributeWithSiblings(from, fn, k, attr, value, "", true)
}

func (a *analyzer) typedAttributeWithSiblings(from, fn, k string, attr *starlarkstruct.Struct, value starlark.Value, prefix string, supplied bool) (starlark.Value, error) {
	kind, _ := attr.Attr("kind")
	if allowed, _ := attr.Attr("values"); supplied && allowed != nil {
		if err := checkAllowed(k, value, allowed.(*starlark.List)); err != nil {
			return nil, fmt.Errorf("%s: %w", fn, err)
		}
	}
	return a.coerceAttribute(from, fn, k, kind, value, prefix)
}

func (a *analyzer) coerceAttribute(from, fn, k string, kind, value starlark.Value, prefix string) (starlark.Value, error) {
	asLabel := func(value starlark.Value) (starlark.Value, error) {
		if text, ok := starlark.AsString(value); ok {
			// Repository declarations may name siblings which the module
			// never imported. Construct their labels without fetching them.
			if prefix != "" && strings.HasPrefix(text, "@") {
				alias, rest, explicit := strings.Cut(text[1:], "//")
				owner, _ := splitRepository(from)
				redirects, extension := a.repos.redirects[prefix]
				dest := redirects[alias]
				_, known := a.repos.imports(owner)[alias]
				// An extension can emit a dependency's repository after its
				// consumer (e.g. rules_distroless filemaps). The extension's
				// complete scope is available by the time the label is read.
				sibling := extension || a.repos.pending[prefix+alias] != nil
				if dest.alias != "" || sibling && !known && alias != "bazel_tools" && validRepo(alias) {
					if !explicit {
						rest = ":" + alias
					}
					repo := prefix + alias
					if dest.alias != "" {
						var err error
						repo, err = a.repos.resolveName("", dest.alias, true)
						if err != nil {
							return nil, err
						}
					}
					text = "@@" + repo + "//" + rest
				}
			}
			l, err := a.parseLabelMode(from, text, true)
			if err != nil {
				return nil, fmt.Errorf("%s: %s: %w", fn, k, err)
			}
			return labelValue{l}, nil
		}
		if _, ok := value.(labelValue); !ok {
			return nil, fmt.Errorf("%s: expected a Label for %s", fn, k)
		}
		return value, nil
	}
	switch kind {
	case starlark.String("label"), starlark.String("files"), starlark.String("executable"):
		if value != starlark.None {
			return asLabel(value)
		}
	case starlark.String("label_list"):
		list, ok := listAttribute(value).(*starlark.List)
		if !ok {
			return nil, fmt.Errorf("%s: expected a list of labels for %s", fn, k)
		}
		items := make([]starlark.Value, 0, list.Len())
		for item := range list.Elements() {
			l, err := asLabel(item)
			if err != nil {
				return nil, err
			}
			items = append(items, l)
		}
		return starlark.NewList(items), nil
	case starlark.String("label_keyed_string_dict"), starlark.String("string_keyed_label_dict"):
		dict, ok := value.(*starlark.Dict)
		if !ok {
			return nil, fmt.Errorf("%s: expected a dictionary for %s", fn, k)
		}
		resolved := starlark.NewDict(dict.Len())
		for _, pair := range dict.Items() {
			if kind == starlark.String("string_keyed_label_dict") {
				if _, ok := starlark.AsString(pair[0]); !ok {
					return nil, fmt.Errorf("%s: expected string keys for %s", fn, k)
				}
				l, err := asLabel(pair[1])
				if err != nil {
					return nil, err
				}
				if err := resolved.SetKey(pair[0], l); err != nil {
					return nil, err
				}
				continue
			}
			l, err := asLabel(pair[0])
			if err != nil {
				return nil, err
			}
			if _, ok := starlark.AsString(pair[1]); !ok {
				return nil, fmt.Errorf("%s: expected string values for %s", fn, k)
			}
			if err := resolved.SetKey(l, pair[1]); err != nil {
				return nil, err
			}
		}
		if resolved.Len() != dict.Len() {
			return nil, fmt.Errorf("%s: duplicate label in %s", fn, k)
		}
		return resolved, nil
	case starlark.String("bool"):
		return boolAttribute(k, value)
	case starlark.String("string"), starlark.String("int"):
		if value.Type() != string(kind.(starlark.String)) {
			return nil, fmt.Errorf("%s: expected %s for %s", fn, kind, k)
		}
	case starlark.String("string_list"):
		value = listAttribute(value)
		var list stringList
		if err := list.Unpack(value); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", fn, k, err)
		}
	case starlark.String("int_list"):
		value = listAttribute(value)
		list, ok := value.(*starlark.List)
		if !ok {
			return nil, fmt.Errorf("%s: expected a list of integers for %s", fn, k)
		}
		for item := range list.Elements() {
			var n int32
			if err := starlark.AsInt(item, &n); err != nil {
				return nil, fmt.Errorf("%s: %s: %w", fn, k, err)
			}
		}
	case starlark.String("string_dict"), starlark.String("string_list_dict"):
		dict, err := stringDictAttr(k, string(kind.(starlark.String)), value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fn, err)
		}
		return dict, nil
	default:
		return nil, fmt.Errorf("%s: unsupported attribute type %s", fn, kind)
	}
	return value, nil
}

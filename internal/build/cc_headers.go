package build

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// rules_cc builds the transitive header depset in Starlark. HeaderInfo
// separately tracks the ordered direct headers exported by a context.
var headerGroups = [...]string{"textual_headers", "modular_public_headers", "modular_private_headers", "separate_module_headers"}

type headerLists map[string]starlark.Tuple

func (h headerLists) record() *starlarkstruct.Struct {
	fields := starlark.StringDict{
		"header_module": starlark.None, "pic_header_module": starlark.None,
		"separate_module": starlark.None, "separate_pic_module": starlark.None,
	}
	for _, key := range headerGroups {
		set := fileSet{direct: h[key]}
		list := starlark.NewList(set.flatten())
		list.Freeze()
		fields[key] = list
	}
	return record("header_info", fields)
}

func createHeaderInfo(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var lists [len(headerGroups)]starlark.Iterable
	var module, pic, separate, separatePic *ruleFile
	params := []any{
		"header_module??", &module, "pic_header_module??", &pic,
		"separate_module??", &separate, "separate_pic_module??", &separatePic,
	}
	for i, key := range headerGroups {
		params = append(params, key+"?", &lists[i])
	}
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, params...); err != nil {
		return nil, err
	}
	if module != nil || pic != nil || separate != nil || separatePic != nil {
		return nil, fmt.Errorf("C++ header modules are unsupported")
	}
	headers := headerLists{}
	for i, list := range lists {
		if list == nil {
			continue
		}
		for item := range starlark.Elements(list) {
			f, ok := item.(*ruleFile)
			if !ok {
				return nil, fmt.Errorf("%s: expected File, got %s", headerGroups[i], item.Type())
			}
			group := headerGroups[i]
			if strings.HasPrefix(group, "modular_") && strings.HasSuffix(f.name, ".inc") {
				group = "textual_headers"
			}
			headers[group] = append(headers[group], f)
		}
	}
	return headers.record(), nil
}

func mergeHeaderInfo(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var own *starlarkstruct.Struct
	var deps, exported *starlark.List
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "header_info", &own, "deps", &deps, "merged_deps", &exported); err != nil {
		return nil, err
	}
	if own.Constructor() != starlark.String("header_info") {
		return nil, fmt.Errorf("expected header_info")
	}
	// Ordinary dependencies contribute to headers, but not direct_headers.
	if exported.Len() == 0 {
		return own, nil
	}
	headers := headerLists{}
	add := func(info *starlarkstruct.Struct) {
		for _, key := range headerGroups {
			v, _ := info.Attr(key)
			for f := range v.(*starlark.List).Elements() {
				headers[key] = append(headers[key], f)
			}
		}
	}
	add(own)
	for item := range exported.Elements() {
		info, ok := item.(*starlarkstruct.Struct)
		if !ok || info.Constructor() != starlark.String("header_info") {
			return nil, fmt.Errorf("expected header_info in merged_deps")
		}
		add(info)
	}
	return headers.record(), nil
}

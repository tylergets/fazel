package build

import (
	"fmt"
	"path"
	"strings"

	"go.starlark.net/starlark"
)

var androidCommon = record("android_common", starlark.StringDict{
	"resource_source_directory": starlark.NewBuiltin("resource_source_directory", androidResourceDir),
	"create_dex_merger_actions": starlark.NewBuiltin("create_dex_merger_actions", unsupportedBuiltin),
})

func androidResourceDir(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var f *ruleFile
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &f); err != nil {
		return nil, err
	}
	// The resource root need not be called "res". Android identifies it
	// by the kind and optional qualifiers of the file's parent directory.
	name, _ := relativeFile(f.name, "")
	if f.directory {
		return starlark.String(name), nil
	}
	parent := path.Dir(name)
	kind, _, _ := strings.Cut(path.Base(parent), "-")
	switch kind {
	case "anim", "animator", "color", "drawable", "font", "interpolator", "layout",
		"menu", "mipmap", "navigation", "raw", "transition", "values", "xml":
		if root := path.Dir(parent); root != "." {
			return starlark.String(root), nil
		}
	}
	return nil, fmt.Errorf("%s: invalid Android resource path %s", fn.Name(), name)
}

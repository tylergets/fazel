package build

import (
	"strings"

	"go.starlark.net/starlark"
)

// Bazel 9 renamed applicable_licenses and moved the metadata providers
// from the execution configuration to the null configuration.
func (a *analyzer) metadataAttr() string {
	if strings.HasPrefix(a.bazelVersion, "9.") {
		return "package_metadata"
	}
	return "applicable_licenses"
}

// A package-wide license can point back at a large root BUILD file. Avoid
// pulling in its packaging toolchains just to read a flag. Resolve the edge
// once, when a rule or aspect actually consumes its providers or files.
type metadataEdge struct {
	a         *analyzer
	pkg, name string
	labels    labelList
	targets   *starlark.List
	files     []*fileSet
}

func (p *loader) metadataEdge(labels labelList) *metadataEdge {
	if len(labels) == 0 {
		return nil
	}
	return &metadataEdge{a: p.a, pkg: p.pkg, name: p.a.metadataAttr(), labels: labels}
}

func (m *metadataEdge) resolve() error {
	if m.targets != nil {
		return nil
	}
	var cfg *analyzer
	if m.name == "package_metadata" {
		cfg = m.a.noConfig()
	} else {
		var err error
		cfg, err = m.a.execution()
		if err != nil {
			return err
		}
	}
	targets := make([]starlark.Value, len(m.labels))
	files := make([]*fileSet, len(m.labels))
	for i, text := range m.labels {
		l, err := m.a.parseLabel(m.pkg, text)
		if err != nil {
			return err
		}
		t, err := cfg.resolve(l, m.pkg)
		if err != nil {
			return err
		}
		d := cfg.dependency(l, t)
		targets[i], files[i] = d, d.files
	}
	m.targets, m.files = starlark.NewList(targets), files
	m.targets.Freeze()
	return nil
}

type metadataView struct {
	starlark.HasAttrs
	edge  *metadataEdge
	files bool
}

func (v *metadataView) Attr(name string) (starlark.Value, error) {
	if name != v.edge.name {
		return v.HasAttrs.Attr(name)
	}
	if err := v.edge.resolve(); err != nil {
		return nil, err
	}
	if v.files {
		return fileAttributes{name: v.edge.files}.Attr(name)
	}
	return v.edge.targets, nil
}

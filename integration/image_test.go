package integration_test

import (
	"os"
	"path/filepath"
	"testing"
)

var imageProject = project{"rules_img 0.3.28 OCI images", "OCI_IMAGES_SRC", []string{
	"//maestro/otel_collector:image", "//tools/oci/hermetic_python:image",
	"//maestro/otel_collector:tarball", "//tools/oci/hermetic_python:tarball",
}, 17}

func imageWorkspace(t testing.TB) {
	t.Helper()
	module, err := os.ReadFile("cc9/MODULE.bazel")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeWorkspace(t, dir, map[string]string{
		"MODULE.bazel": string(module) + `
bazel_dep(name="rules_img", version="0.3.28")
bazel_dep(name="bazel_features", version="1.55.0")`,
		"tools/oci/BUILD": "",
		"tools/oci/defs.bzl": `load("@rules_img//img:layer.bzl", "image_layer")
load("@rules_img//img:image.bzl", "image_manifest")

def package_image(name, service, config):
    native.genrule(name="run", outs=["entrypoint"], srcs=["run.sh"], cmd="cat $< > $@", executable=True)
    image_layer(
        name="rootfs",
        srcs={"/etc/config":config, "/app/run":":run"},
        symlinks={"/usr/bin/run":"/app/run"},
    )
    image_manifest(name=name, layers=[":rootfs"], env={"SERVICE": service}, entrypoint=["/app/run"])
    native.filegroup(name="tarball", srcs=[":"+name], output_group="oci_tarball")`,
		"maestro/otel_collector/BUILD": `load("//tools/oci:defs.bzl", "package_image")
package_image(name="image", service="collector", config="config.yaml")`,
		"maestro/otel_collector/config.yaml": "receivers: {}\n",
		"maestro/otel_collector/run.sh":      "#!/bin/sh\nexec otelcol --config=/etc/config\n",
		"tools/oci/hermetic_python/BUILD": `load("//tools/oci:defs.bzl", "package_image")
package_image(name="image", service="python", config="main.py")`,
		"tools/oci/hermetic_python/main.py": "print('ready')\n",
		"tools/oci/hermetic_python/run.sh":  "#!/bin/sh\nexec python3 /etc/config\n",
	})
	t.Setenv(imageProject.src, dir)
}

func TestOCIImages(t *testing.T) {
	s := setup(t)
	imageWorkspace(t)
	p := imageProject
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		t.Helper()
		flags := append([]string{"--jobs=8", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}, p.targets...)
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", flags...)...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	targets := append([]string{"--repository_disable_download"}, p.targets...)
	t.Setenv("USE_BAZEL_VERSION", "")
	dir := p.checkout(t)
	s.build(t, dir, t.TempDir(), targets...)
	got := p.products(t, filepath.Join(dir, "fazel-bin"))
	// Only the external repository separator differs between loader modes.
	const labels = "/img/settings/empty_additional_image_labels.txt"
	got["external/rules_img+"+labels] = got["external/rules_img~"+labels]
	delete(got, "external/rules_img~"+labels)
	compareProducts(t, want, got)
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	p.targets = targets
	dir, local, _ := s.checkProjectCaches(t, p, want)
	for _, workspace := range []string{dir, ref} {
		writeWorkspace(t, workspace, map[string]string{"maestro/otel_collector/config.yaml": "receivers: {otlp: {}}\n"})
	}
	edited := build()
	const tar = "maestro/otel_collector/image_oci_layout.tar"
	if want[tar] == edited[tar] {
		t.Fatal("configuration change did not reach OCI tarball")
	}
	if st := s.build(t, dir, local, targets...); !st.Hit || st.Executed != 3 || st.Restored != 6 {
		t.Fatalf("expected one layer, manifest and tarball after editing the collector: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

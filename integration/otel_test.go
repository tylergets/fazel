package integration_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var otelProject = project{"OpenTelemetry Go 1.48.0", goGenerator.src, []string{"//lib/observability:observability"}, 920}

// Generate the complete OTLP/HTTP exporter graph with go_deps. In particular,
// internal/observ imports internal/global from another OpenTelemetry module.
func otelWorkspace(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	sum, err := os.ReadFile("otel.sum")
	if err != nil {
		t.Fatal(err)
	}
	var mod strings.Builder
	mod.WriteString("module example.org/demo\ngo 1.26.0\nrequire (\n")
	const importPath = "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	for line := range strings.Lines(string(sum)) {
		fields := strings.Fields(line)
		if len(fields) == 3 && !strings.HasSuffix(fields[1], "/go.mod") {
			mod.WriteString("\t" + fields[0] + " " + fields[1])
			if fields[0] != importPath {
				mod.WriteString(" // indirect")
			}
			mod.WriteByte('\n')
		}
	}
	mod.WriteString(")\n")
	const exporter = "io_opentelemetry_go_otel_exporters_otlp_otlptrace_otlptracehttp"
	writeWorkspace(t, dir, map[string]string{
		// All transitive versions are explicit. Use Gazelle's fast selection
		// mode so no metadata for unrelated tools is needed from the network.
		"MODULE.bazel": "module(name=\"demo\")\n" + goGeneratorModule(t, dir) + `
bazel_dep(name="protobuf", version="36.2")
bazel_dep(name="rules_python", version="2.5.2")
bazel_dep(name="bazel_lib", version="3.7.0")
bazel_dep(name="gazelle", version="0.55.0")
bazel_dep(name="package_metadata", version="0.0.7")
go_deps = use_extension("@gazelle//:extensions.bzl", "go_deps")
go_deps.config(version_selection="fast_imprecise")
go_deps.from_file(go_mod="//:go.mod")
use_repo(go_deps, "` + exporter + `")`,
		"go.mod": mod.String(),
		"go.sum": string(sum),
		"BUILD":  `exports_files(["go.mod", "go.sum"])`,
		"lib/observability/BUILD": `load("@rules_go//go:def.bzl", "go_library")
go_library(name="observability", importpath="example.org/demo/lib/observability",
    srcs=["export.go"], deps=["@` + exporter + `//:otlptracehttp"])`,
		"lib/observability/export.go": `package observability
import "` + importPath + `"
var Export = otlptracehttp.New
`,
	})
	t.Setenv(otelProject.src, dir)
}

func editOtel(t testing.TB, dir string) {
	editArchiveSource(t, filepath.Join(dir, "lib/observability/export.go"), "var Export", "var NewExporter")
}

func BenchmarkOpenTelemetry(b *testing.B) {
	otelWorkspace(b)
	benchmarkProjects(b, []project{otelProject}, `- Reproduce with `+"`./scripts/benchmark.sh --otel 3`"+`. Gazelle 0.55.0
  resolves an explicit module list with fast_imprecise and generates BUILD
  files for the OTLP/HTTP exporter, gRPC, Protobuf and their dependencies.
  The file proxy is pinned by Nix. Both tools use primed Go module and
  compiler caches for Gazelle's own bootstrap.
- Eight jobs, alternating tool order, Bazel batch mode with processwrapper
  sandboxing and a pre-extracted installation. Checkout and verification
  are untimed. HTTP workers start with empty build caches.
- Renaming the consumer's exported variable changes its Go export data and
  reruns one compilation. The 176 imported libraries stay cached.
`)
}

func TestOpenTelemetry(t *testing.T) {
	s := setup(t)
	gazelleCaches(t, "OTEL_MODULE_PROXY")
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	otelWorkspace(t)
	p := otelProject
	ref, root := p.checkout(t), t.TempDir()
	build := func() map[string]fingerprint {
		t.Helper()
		flags := []string{"--jobs=8", "--spawn_strategy=processwrapper-sandbox", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}
		flags = append(flags, gazelleRepoFlags...)
		run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", append(flags, otelProject.targets...)...)...)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build()
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	editOtel(t, ref)
	editOtel(t, dir)
	edited := build()
	const out = "lib/observability/observability.x"
	if want[out] == edited[out] {
		t.Fatal("export edit did not change Go export data")
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 1 || st.Restored != p.actions()-1 {
		t.Fatalf("export edit after HTTP restore: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))
}

package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fazel/internal/cache"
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
			if fields[0] != importPath && fields[0] != "go.opentelemetry.io/otel/sdk" {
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
use_repo(go_deps, "` + exporter + `", "io_opentelemetry_go_otel_sdk")`,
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
- The first same-checkout build verifies previously published Go archives,
  export data and import lists. The repeat can reuse local verification
  stamps for unchanged groups of intermediate files.
- Renaming the consumer's exported variable changes its Go export data and
  reruns one compilation. The 176 imported libraries stay cached.
`)
}

func buildOtel(t testing.TB, ref, root, target string) {
	t.Helper()
	flags := []string{"--jobs=8", "--spawn_strategy=processwrapper-sandbox", "--shell_executable=" + os.Getenv("EXAMPLES_SHELL")}
	flags = append(flags, gazelleRepoFlags...)
	run(t, ref, os.Getenv("BAZEL_9"), bazel9Args(root, "build", append(flags, target)...)...)
}

// Change only a trailing comment so each build has a new action key but
// all products, including the compiled consumer, must match the same oracle.
func BenchmarkOpenTelemetryEdits(b *testing.B) {
	s := setup(b)
	gazelleCaches(b, "OTEL_MODULE_PROXY")
	b.Setenv("USE_BAZEL_VERSION", "9.3.3")
	otelWorkspace(b)
	p := otelProject
	ref := p.checkout(b)
	buildOtel(b, ref, b.TempDir(), p.targets[0])
	want := p.products(b, filepath.Join(ref, "bazel-bin"))
	const source = "lib/observability/export.go"
	original, err := os.ReadFile(filepath.Join(ref, source))
	if err != nil {
		b.Fatal(err)
	}
	type client struct {
		suite
		name, dir, disk string
	}
	args := p.buildArgs()
	var clients []client
	for _, name := range []string{"fazel", "baseline"} {
		tool := s
		if name == "baseline" {
			tool.binary = os.Getenv("FAZEL_BENCHMARK_BASELINE")
			if tool.binary == "" {
				continue
			}
		}
		c := client{tool, name, p.checkout(b), b.TempDir()}
		c.build(b, c.dir, c.disk, args...)
		if st := c.build(b, c.dir, c.disk, args...); !st.Hit || st.Restored != p.actions() {
			b.Fatalf("%s warm: %+v", c.name, st)
		}
		clients = append(clients, c)
	}
	samples := buildSamples{}
	i := 0
	for b.Loop() {
		b.StopTimer()
		i++
		for _, c := range clients {
			writeWorkspace(b, c.dir, map[string]string{source: fmt.Sprintf("%s// edit %d\n", original, i)})
			b.StartTimer()
			start := time.Now()
			st := c.build(b, c.dir, c.disk, args...)
			wall := time.Since(start)
			b.StopTimer()
			if !st.Hit || st.Evaluations != 0 || st.Executed != 1 || st.Restored != p.actions()-1 {
				b.Fatalf("%s edit: %+v", c.name, st)
			}
			compareProducts(b, want, p.products(b, filepath.Join(c.dir, "fazel-bin")))
			samples.record(b, c.name, wall, st, len(want))
		}
		slices.Reverse(clients)
		b.StartTimer()
	}
	samples.report(b)
}

func TestOpenTelemetry(t *testing.T) {
	s := setup(t)
	gazelleCaches(t, "OTEL_MODULE_PROXY")
	t.Setenv("USE_BAZEL_VERSION", "9.3.3")
	otelWorkspace(t)
	p := otelProject
	ref, root := p.checkout(t), t.TempDir()
	build := func(target string) map[string]fingerprint {
		t.Helper()
		buildOtel(t, ref, root, target)
		return p.products(t, filepath.Join(ref, "bazel-bin"))
	}
	want := build(otelProject.targets[0])
	p.targets = p.buildArgs()
	dir, local, _ := s.checkProjectCaches(t, p, want)
	// Verify the published archive, export data and imports as a group.
	// The next build needs those intermediates for a downstream miss.
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Restored != p.actions() {
		t.Fatalf("warm exporter: %+v", st)
	}
	editOtel(t, ref)
	editOtel(t, dir)
	edited := build(otelProject.targets[0])
	const out = "lib/observability/observability.x"
	if want[out] == edited[out] {
		t.Fatal("export edit did not change Go export data")
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Executed != 1 || st.Restored != p.actions()-1 {
		t.Fatalf("export edit after HTTP restore: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))

	// Damage only the small sibling. The unchanged archive cannot vouch
	// for the other files from the same compilation.
	imports, err := filepath.Glob(filepath.Join(dir, "fazel-bin/external/*/otlptracehttp.imports"))
	if err != nil || len(imports) != 1 {
		t.Fatalf("expected an exporter import list: %v %v", imports, err)
	}
	info, err := os.Stat(imports[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteFile(imports[0], make([]byte, info.Size()), info.Mode()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(imports[0], info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if st := s.build(t, dir, local, p.targets...); !st.Hit || st.Restored != p.actions() {
		t.Fatalf("repair import list: %+v", st)
	}
	compareProducts(t, edited, p.products(t, filepath.Join(dir, "fazel-bin")))

	// Link the restored archives and package the resulting executable. The
	// link also consumes the generated metadata for all 22 Go modules.
	for _, w := range []string{ref, dir} {
		addTraceImage(t, w)
	}
	const image = "//maestro/otel_collector:tarball"
	p.count += 13 // main package and binary, repo mapping, labels and image outputs
	want = build(image)
	st := s.build(t, dir, local, "--repository_disable_download", "--jobs=8", image)
	if st.Restored != otelProject.actions() || st.Executed != 29 {
		t.Fatalf("expected to reuse the exporter: %+v", st)
	}
	compareProducts(t, want, p.products(t, filepath.Join(dir, "fazel-bin")))
	const meta = "fastbuild-noconfig/bin"
	modules := p.scan(t, filepath.Join(ref, "bazel-out", meta), ref)
	if len(modules) != 22 {
		t.Fatalf("got %d module metadata files", len(modules))
	}
	compareProducts(t, modules, p.scan(t, filepath.Join(dir, "fazel-out", meta), dir))
	checkTraceExport(t, filepath.Join(dir, "fazel-bin/lib/observability/send_/send"))
	t.Logf("%d image and Go products matched Bazel; received OTLP trace", len(want)+len(modules))
}

func addTraceImage(t *testing.T, dir string) {
	t.Helper()
	editArchiveSource(t, filepath.Join(dir, "MODULE.bazel"), `module(name="demo")`, `module(name="demo")
bazel_dep(name="rules_img", version="0.3.28")
bazel_dep(name="bazel_features", version="1.55.0")`)
	editArchiveSource(t, filepath.Join(dir, "lib/observability/BUILD"), `"go_library")`, `"go_library", "go_binary")
go_binary(name="send", srcs=["main.go"], visibility=["//visibility:public"], deps=[
    ":observability", "@io_opentelemetry_go_otel_sdk//trace",
    "@io_opentelemetry_go_otel_exporters_otlp_otlptrace_otlptracehttp//:otlptracehttp",
])`)
	writeWorkspace(t, dir, map[string]string{
		"maestro/otel_collector/BUILD": `load("@rules_img//img:image.bzl", "image_from_binary")
image_from_binary(name="image", binary="//lib/observability:send", path="/app/collector")
filegroup(name="tarball", srcs=[":image"], output_group="oci_tarball")`,
		"lib/observability/main.go": `package main
import (
    "context"
    "os"
    "example.org/demo/lib/observability"
    "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
    "go.opentelemetry.io/otel/sdk/trace"
)
func main() {
    ctx := context.Background()
    exporter, err := observability.NewExporter(ctx, otlptracehttp.WithEndpointURL(os.Args[1]),
        otlptracehttp.WithCompression(otlptracehttp.NoCompression))
    if err != nil { panic(err) }
    provider := trace.NewTracerProvider(trace.WithSyncer(exporter), trace.WithSampler(trace.AlwaysSample()))
    _, span := provider.Tracer("consumer").Start(ctx, "fazel-export-check")
    span.End()
    if err := provider.Shutdown(ctx); err != nil { panic(err) }
}
`,
	})
}

func checkTraceExport(t *testing.T, program string) {
	t.Helper()
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.Path != "/v1/traces" ||
			r.Header.Get("Content-Type") != "application/x-protobuf" || !bytes.Contains(body, []byte("fazel-export-check")) {
			t.Errorf("unexpected OTLP request: %s %s (%d bytes, %v)", r.Method, r.URL, len(body), err)
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		received.Add(1)
	}))
	defer server.Close()
	run(t, t.TempDir(), program, server.URL+"/v1/traces")
	if n := received.Load(); n != 1 {
		t.Fatalf("expected one trace request, got %d", n)
	}
}

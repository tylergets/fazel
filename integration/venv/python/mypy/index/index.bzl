load("//python:py_info.bzl", "PyInfo")
load("//python/private:target_srcs.bzl", "PySourcesInfo", "target_sources_aspect")

def _index(ctx):
    sources = ctx.attr.dep[PySourcesInfo]
    py = ctx.attr.dep[PyInfo]
    report = ctx.actions.declare_file("index.txt")
    ctx.actions.write(report, "\n".join([
        "modules: " + ",".join(sources.first_party_modules.to_list()),
        "lint: " + ",".join([f.short_path for f in sources.srcs.to_list()]),
        "imports: " + ",".join(py.imports.to_list()),
    ]))
    hashes = ctx.actions.declare_file("sources.sha256")
    args = ctx.actions.args().add(hashes).add_all(py.transitive_sources)
    ctx.actions.run_shell(
        inputs = py.transitive_sources,
        outputs = [hashes],
        arguments = [args],
        command = 'out="$1"; shift; sha256sum "$@" > "$out"',
        use_default_shell_env = True,
    )
    return [DefaultInfo(files = depset([report, hashes]))]

source_index = rule(
    implementation = _index,
    attrs = {"dep": attr.label(aspects = [target_sources_aspect], providers = [PyInfo])},
)

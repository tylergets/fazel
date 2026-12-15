load("//python/ruff:py_ruff_aspect.bzl", "py_ruff_aspect")

def _runtime(ctx):
    py = struct(py3_runtime = struct(
        interpreter = ctx.file.python,
        files = depset([ctx.file.python]),
    ))
    return [platform_common.ToolchainInfo(
        py_toolchain = py,
        py_toolchain_exec = py,
        entrypoint = ctx.file.entrypoint,
        process_wrapper = ctx.file.wrapper,
        _experimental_windows_use_source_deps_in_place = False,
    )]

runtime = rule(
    implementation = _runtime,
    attrs = {
        "entrypoint": attr.label(allow_single_file = True),
        "python": attr.label(allow_single_file = True),
        "wrapper": attr.label(allow_single_file = True),
    },
)

def _lint(ctx):
    return [DefaultInfo(files = ctx.attr.dep[OutputGroupInfo].py_ruff_checks)]

lint = rule(
    implementation = _lint,
    attrs = {"dep": attr.label(aspects = [py_ruff_aspect])},
)

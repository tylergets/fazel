load("@rules_python//python:py_info.bzl", "PyInfo")

def _roundtrip(ctx):
    lib = ctx.attr.lib
    out = ctx.actions.declare_file(ctx.label.name + ".pb")
    paths = [ctx.bin_dir.path]
    for entry in lib[PyInfo].imports.to_list():
        path = entry.removeprefix(ctx.workspace_name + "/")
        paths.append(ctx.bin_dir.path + "/" + path if "_virtual_imports" in path else path)
    ctx.actions.run(
        executable = ctx.attr.python,
        arguments = ["-IBS", ctx.file.script.path, out.path] + paths,
        inputs = depset([ctx.file.script], transitive = [lib[DefaultInfo].default_runfiles.files]),
        outputs = [out],
        mnemonic = "MathOptRequest",
    )
    return [DefaultInfo(files = depset([out]))]

roundtrip = rule(
    implementation = _roundtrip,
    attrs = {
        "lib": attr.label(providers = [PyInfo]),
        "python": attr.string(),
        "script": attr.label(allow_single_file = [".py"]),
    },
)

def _render(ctx):
    out = ctx.actions.declare_file("report.bin")
    ctx.actions.run(
        executable = ctx.executable.tool,
        arguments = [out.path],
        outputs = [out],
        use_default_shell_env = True,
    )
    return [DefaultInfo(files = depset([out]))]

render = rule(
    implementation = _render,
    attrs = {"tool": attr.label(executable = True, cfg = "exec")},
)

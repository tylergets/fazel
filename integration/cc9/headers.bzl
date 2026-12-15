"""Export direct headers and link inputs through a diamond of upstream CcInfo providers."""

load("@rules_cc//cc/common:cc_common.bzl", "cc_common")
load("@rules_cc//cc/common:cc_info.bzl", "CcInfo")

def _library(ctx):
    compilation = cc_common.create_compilation_context(
        headers = depset(ctx.files.public),
        direct_public_headers = ctx.files.public,
        direct_private_headers = ctx.files.private,
        direct_textual_headers = ctx.files.textual,
        includes = depset(["include/" + ctx.label.name, "common"]),
        defines = depset(["SHARED", "FLAG_" + ctx.label.name]),
        local_defines = depset(["LOCAL_" + ctx.label.name]),
    )
    linking = cc_common.create_linking_context(linker_inputs = depset(
        [cc_common.create_linker_input(owner = ctx.label)],
        order = "topological",
    ))
    own = CcInfo(compilation_context = compilation, linking_context = linking)
    return [cc_common.merge_cc_infos(
        direct_cc_infos = [own],
        cc_infos = [dep[CcInfo] for dep in ctx.attr.deps],
    )]

header_library = rule(
    implementation = _library,
    attrs = {
        "public": attr.label_list(allow_files = True),
        "private": attr.label_list(allow_files = True),
        "textual": attr.label_list(allow_files = True),
        "deps": attr.label_list(providers = [CcInfo]),
    },
)

def describe_headers(targets):
    merged = cc_common.merge_cc_infos(direct_cc_infos = [t[CcInfo] for t in targets])
    c = merged.compilation_context
    lines = [
        str([f.path for f in group])
        for group in [c.headers.to_list(), c.direct_headers, c.direct_public_headers, c.direct_private_headers, c.direct_textual_headers]
    ]
    lines.extend([str(d.to_list()) for d in [c.defines, c.local_defines, c.includes]])
    lines.append(str([item.owner.name for item in merged.linking_context.linker_inputs.to_list()]))
    return lines

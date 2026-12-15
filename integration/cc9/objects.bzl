"""Exercise rules_cc's public compile API, including both object variants."""

load("@rules_cc//cc:find_cc_toolchain.bzl", "find_cc_toolchain", "use_cc_toolchain")
load("@rules_cc//cc/common:cc_common.bzl", "cc_common")
load("@rules_cc//cc/common:cc_info.bzl", "CcInfo")

def _objects(ctx):
    cc = find_cc_toolchain(ctx)
    config = cc_common.configure_features(
        ctx = ctx,
        cc_toolchain = cc,
        requested_features = ctx.features,
        unsupported_features = ctx.disabled_features,
    )
    compilation, outputs = cc_common.compile(
        actions = ctx.actions,
        feature_configuration = config,
        cc_toolchain = cc,
        name = ctx.label.name,
        srcs = ctx.files.srcs,
        public_hdrs = ctx.files.hdrs,
        compilation_contexts = [dep[CcInfo].compilation_context for dep in ctx.attr.deps],
        user_compile_flags = ["-Wextra"],
        defines = ["CLIENT=3"],
    )
    return [
        CcInfo(compilation_context = compilation),
        DefaultInfo(files = depset(outputs.objects + outputs.pic_objects)),
    ]

objects = rule(
    implementation = _objects,
    fragments = ["cpp"],
    toolchains = use_cc_toolchain(),
    attrs = {
        "srcs": attr.label_list(allow_files = [".cc", ".c"]),
        "hdrs": attr.label_list(allow_files = [".h"]),
        "deps": attr.label_list(providers = [CcInfo]),
    },
)

"""Make compiler flags observable even when they do not affect object bytes."""

load("@rules_cc//cc:find_cc_toolchain.bzl", "find_cc_toolchain", "use_cc_toolchain")
load("@rules_cc//cc/common:cc_common.bzl", "cc_common")
load("@rules_cc//cc/common:cc_helper.bzl", "cc_helper")
load("@rules_cc//cc/common:semantics.bzl", "semantics")
load(":headers.bzl", "describe_headers")

def _impl(ctx):
    cc = find_cc_toolchain(ctx)
    cc_helper.report_invalid_options(cc, ctx.fragments.cpp)
    config = cc_common.configure_features(
        ctx = ctx,
        cc_toolchain = cc,
        requested_features = ctx.features,
        unsupported_features = ctx.disabled_features,
    )
    variables = cc_common.create_compile_variables(
        cc_toolchain = cc,
        feature_configuration = config,
        source_file = "file.cc",
        output_file = "file.o",
        user_compile_flags = ctx.fragments.cpp.cxxopts,
        use_pic = ctx.attr.use_pic,
        preprocessor_defines = depset(["SIZE=2", "CLIENT"]),
        includes = ["config.h"],
        quote_include_directories = depset(["quoted"]),
        include_directories = depset(["inc", "shared"]),
        local_includes = depset(["shared", "local"]),
        system_include_directories = depset(["sys"]),
    )
    argv = cc_common.get_memory_inefficient_command_line(
        feature_configuration = config,
        action_name = "c++-compile",
        variables = variables,
    )
    enabled = [
        name
        for name in ["fastbuild", "opt", "pic", "random_seed", "treat_warnings_as_errors"]
        if cc_common.is_enabled(feature_configuration = config, feature_name = name)
    ]
    lines = [str(argv), str(enabled), str(ctx.fragments.platform.platform), str(ctx.fragments.platform.host_platform)]
    substitutions = cc_helper.get_toolchain_global_make_variables(cc, config)
    substitutions.update(cc_helper.get_cc_flags_make_variable(ctx, config, cc))
    lines.append(str(sorted(substitutions.items())))
    lines.append(str([str(t.label) for t in cc_helper.get_cc_runtimes(ctx, True)]))
    lines.append(str(cc_helper.get_cc_runtimes_copts(ctx) + cc_helper.get_copts(ctx, config, substitutions)))
    lines.append(str(cc_helper.defines(ctx, substitutions)))
    lines.append(str(cc_helper.include_dirs(ctx, substitutions)))
    lines.append(ctx.attr._abi[config_common.FeatureFlagInfo].value)
    if ctx.attr.exported:
        lines.extend(describe_headers(ctx.attr.exported))
    for inputs in [cc_helper.get_srcs(ctx), cc_helper.get_private_hdrs(ctx), cc_helper.get_public_hdrs(ctx)]:
        lines.append(str([(f.path, str(label)) for f, label in inputs]))
    lines.append(str([f.path for f in ctx.files.hdrs]))
    lines.append(str([f.path for f in ctx.files.deps]))
    lines.append(str(ctx.attr.tags))
    lines.append(ctx.file._def_parser.path if ctx.file._def_parser else "no parser")
    lines.append(str([ctx.attr._libc_top, ctx.attr._zipper, ctx.file._zipper]))
    variables = ctx.var
    lines.extend([str((k, variables[k])) for k in sorted(variables.keys())])
    if "CC" in variables:
        lines.append(ctx.expand_make_variables("flags", "$(CC) $(AR) $(LD)", {"LD": "override"}))
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.write(out, "\n".join(lines))
    return [DefaultInfo(files = depset([out]))]

flags = rule(
    implementation = _impl,
    toolchains = use_cc_toolchain() + semantics.get_runtimes_toolchain(),
    fragments = ["cpp", "platform"],
    attrs = {
        "_def_parser": semantics.get_def_parser(),
        "_libc_top": attr.label(default = configuration_field(fragment = "cpp", name = "libc_top")),
        "_zipper": attr.label(
            default = configuration_field(fragment = "cpp", name = "zipper"),
            allow_single_file = True,
            cfg = "exec",
        ),
        "_abi": attr.label(default = ":abi", providers = [config_common.FeatureFlagInfo]),
        "use_pic": attr.bool(default = True),
        "copts": attr.string_list(),
        "defines": attr.string_list(),
        "exported": attr.label_list(),
        "includes": attr.string_list(),
        "srcs": attr.label_list(allow_files = True, flags = ["DIRECT_COMPILE_TIME_INPUT"]),
        "hdrs": attr.label_list(allow_files = True, flags = ["ORDER_INDEPENDENT", "DIRECT_COMPILE_TIME_INPUT"]),
        "deps": attr.label_list(allow_files = [".ld"], flags = ["SKIP_ANALYSIS_TIME_FILETYPE_CHECK"]),
    },
)

def _variables_impl(ctx):
    return [platform_common.TemplateVariableInfo({"BUILD_TAG": ctx.label.name})]

variables = rule(implementation = _variables_impl)

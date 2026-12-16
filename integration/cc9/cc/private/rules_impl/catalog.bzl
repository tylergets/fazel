load("//cc/toolchains:cc_toolchain_info.bzl", "ActionTypeSetInfo")
load("@rules_cc//cc:cc_toolchain_config_lib.bzl", "feature", "flag_group", "flag_set", "with_feature_set")
load("@rules_cc//cc:find_cc_toolchain.bzl", "use_cc_toolchain")
load("@rules_cc//cc/common:cc_common.bzl", "cc_common")
load("@rules_cc//cc/private/rules_impl/fdo:fdo_context.bzl", "create_fdo_context")
load(":function_providing_rule.bzl", "proxy", "wrap_starlark_function")

Settings = provider(fields = ["values"])

def _settings(ctx):
    return [Settings(values = (
        ctx.bin_dir.path,
        sorted(ctx.var.items()),
        ctx.configuration.is_tool_configuration(),
        ctx.features,
        ctx.disabled_features,
    ))]

settings = rule(implementation = _settings)
fixed_settings = rule(implementation = _settings, cfg = config.none())

_CPP = Label("@bazel_tools//tools/cpp:toolchain_type")

def _catalog(ctx):
    if ctx.attr.base[Settings].values != ctx.attr.tool[Settings].values:
        fail("config.none() must discard the execution configuration")
    lines = [str(ctx.attr.base[Settings].values), str(ctx.attr.current[Settings].values)]
    lines.append(str(ctx.attr._compiler_settings[Settings].values))
    compiler = ctx.exec_groups["cpp_compile"].toolchains[_CPP]
    cc = getattr(compiler, "cc", compiler)
    lines.append(str((cc.compiler, cc.cpu, ctx.var["CC"])))
    fdo = create_fdo_context(
        llvm_profdata = None,
        all_files = cc.all_files,
        zipper = None,
        cc_toolchain_config_info = None,
        coverage_enabled = ctx.configuration.coverage_enabled,
        feature_configuration = cc_common.configure_features(ctx = ctx, cc_toolchain = cc),
    )
    lines.append(repr(fdo))
    lines.append(str((_CPP in ctx.toolchains, _CPP in ctx.exec_groups["index"].toolchains)))
    for target in ctx.attr.actions:
        lines.append(str(target.label))
        actions = target[ActionTypeSetInfo].actions.to_list()
        lines.extend([str(action.label) + " " + action.name for action in actions])
        # Compare nested feature providers as textproto, as rules_cc does
        # when checking the conversion of rule-based toolchains.
        flags = feature(
            name = target.label.name,
            enabled = True,
            flag_sets = [flag_set(
                actions = [a.name for a in actions],
                flag_groups = [flag_group(flags = ["-DNAME=\"two words\"", "-I%{include_paths}"], iterate_over = "include_paths")],
                with_features = [with_feature_set(not_features = ["opt"])],
            )],
        )
        lines.append(proto.encode_text(flags))
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.run_shell(
        outputs = [out],
        arguments = [out.path] + lines,
        command = """printf '%s\\n' "${@:2}" > "$1" """,
        exec_group = "index",
    )
    return [DefaultInfo(files = depset([out]))]

catalog_impl = wrap_starlark_function(_catalog)

catalog = rule(
    implementation = proxy,
    fragments = ["cpp"],
    subrules = [create_fdo_context],
    exec_groups = {
        "cpp_compile": exec_group(
            toolchains = use_cc_toolchain(),
            exec_compatible_with = ["@platforms//os:linux"],
        ),
        "index": exec_group(),
    },
    attrs = {
        "_compiler_settings": attr.label(default = Label(":settings"), cfg = config.exec(exec_group = "cpp_compile")),
        "_impl_delegate": attr.label(default = Label(":delegate"), cfg = "exec"),
        "actions": attr.label_list(providers = [ActionTypeSetInfo]),
        "base": attr.label(cfg = config.none(), providers = [Settings]),
        "current": attr.label(providers = [Settings]),
        "tool": attr.label(cfg = "exec", providers = [Settings]),
    },
)

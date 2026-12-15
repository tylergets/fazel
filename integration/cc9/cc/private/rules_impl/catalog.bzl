load("//cc/toolchains:cc_toolchain_info.bzl", "ActionTypeSetInfo")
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

def _catalog(ctx):
    if ctx.attr.base[Settings].values != ctx.attr.tool[Settings].values:
        fail("config.none() must discard the execution configuration")
    lines = [str(ctx.attr.base[Settings].values), str(ctx.attr.current[Settings].values)]
    for target in ctx.attr.actions:
        lines.append(str(target.label))
        lines.extend([str(action.label) + " " + action.name for action in target[ActionTypeSetInfo].actions.to_list()])
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    ctx.actions.write(out, "\n".join(lines) + "\n")
    return [DefaultInfo(files = depset([out]))]

catalog_impl = wrap_starlark_function(_catalog)

catalog = rule(
    implementation = proxy,
    attrs = {
        "_impl_delegate": attr.label(default = Label(":delegate"), cfg = "exec"),
        "actions": attr.label_list(providers = [ActionTypeSetInfo]),
        "base": attr.label(cfg = config.none(), providers = [Settings]),
        "current": attr.label(providers = [Settings]),
        "tool": attr.label(cfg = "exec", providers = [Settings]),
    },
)

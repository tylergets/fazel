load("//cc/toolchains:actions.bzl", "cc_action_type_set")
load(":catalog.bzl", "catalog", "catalog_impl", "fixed_settings", "settings")

catalog_impl(name = "delegate")

settings(name = "settings")

fixed_settings(name = "fixed")

cc_action_type_set(
    name = "filtered",
    actions = [
        "//cc/toolchains/actions:compile_actions_without_header_parsing",
        "//cc/toolchains/actions:link_actions",
    ],
    excludes = ["//cc/toolchains/actions:c_compile"],
)

catalog(
    name = "catalog",
    actions = ["//cc/toolchains/actions:all_actions", ":filtered"],
    base = ":settings",
    current = ":settings",
    tool = ":fixed",
)

load(":flags.bzl", "flags", "variables")

variables(name = "tag")

flags(
    name = "compiler",
    toolchains = [":tag", "@rules_cc//cc:current_cc_toolchain"],
)

flags(name = "plain")

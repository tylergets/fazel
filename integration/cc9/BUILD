load(":flags.bzl", "flags", "variables")

variables(name = "tag")

filegroup(name = "headers", srcs = ["public.h", "api.h"])

flags(
    name = "compiler",
    srcs = ["file.cc", "internal.h"],
    hdrs = select({"//conditions:default": ["public.h", ":api.h"]}),
    deps = [":headers"],
    tags = ["local", "compiler-options"],
    toolchains = [":tag", "@rules_cc//cc:current_cc_toolchain"],
)

flags(name = "plain", tags = ["__DONT_DEPEND_ON_DEF_PARSER__"])

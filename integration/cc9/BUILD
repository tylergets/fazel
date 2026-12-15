load(":flags.bzl", "flags", "variables")

variables(name = "tag")

config_feature_flag(name = "abi", allowed_values = ["portable", "host"], default_value = "host")
config_setting(name = "host", flag_values = {":abi": "host"})

filegroup(name = "headers", srcs = ["public.h", "api.h"])

flags(
    name = "compiler",
    copts = ["$(CC_FLAGS)", "-DTOOL=$(C_COMPILER) -DABI=$(ABI)", "-DNAME='two words'"],
    defines = select({
        ":host": ["ARCH=$(TARGET_CPU)", "MODE=$(COMPILATION_MODE)"],
        "//conditions:default": ["PORTABLE"],
    }),
    includes = ["include/$(TARGET_CPU)", "include/../generated"],
    srcs = ["file.cc", "internal.h"],
    hdrs = select({"//conditions:default": ["public.h", ":api.h"]}),
    deps = [":headers"],
    tags = ["local", "compiler-options"],
    toolchains = [":tag", "@rules_cc//cc:current_cc_toolchain"],
)

flags(name = "plain", tags = ["__DONT_DEPEND_ON_DEF_PARSER__"])

load(":flags.bzl", "flags", "variables")
load(":headers.bzl", "header_library")
load(":objects.bzl", "objects")

variables(name = "tag")

config_feature_flag(name = "abi", allowed_values = ["portable", "host"], default_value = "host")
config_setting(name = "host", flag_values = {":abi": "host"})

filegroup(name = "headers", srcs = ["public.h", "api.h"])

header_library(name = "base", public = ["internal.h"])
header_library(name = "left", public = ["public.h", "api.h", "detail.inc"], private = ["internal.h"], deps = [":base"])
header_library(name = "right", public = ["api.h"], private = ["public.h"], textual = ["detail.inc"], deps = [":base"])

genrule(name = "generate", outs = ["generated.h"], cmd = "echo '#define GENERATED 17' > $@")

objects(
    name = "client",
    srcs = ["file.cc", "source.c"],
    hdrs = [":generated.h"],
    deps = [":left"],
)

flags(
    name = "compiler",
    use_pic = select({":host": 0, "//conditions:default": 1}),
    exported = [":left", ":right"],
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

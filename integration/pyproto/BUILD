load("@protobuf//bazel:py_proto_library.bzl", "py_proto_library")
load("@protobuf//bazel:proto_library.bzl", "proto_library")
load("@protobuf//bazel/toolchains:proto_lang_toolchain.bzl", "proto_lang_toolchain")
load("@rules_python//python:py_library.bzl", "py_library")
load(":roundtrip.bzl", "roundtrip")

py_library(
    name = "runtime",
    srcs = glob(["runtime/google/protobuf/**/*.py"]),
    imports = ["runtime"],
)

proto_lang_toolchain(
    name = "lang",
    command_line = "--python_out=%s",
    runtime = ":runtime",
    toolchain_type = "@protobuf//bazel/private:python_toolchain_type",
)

roundtrip(
    name = "request",
    lib = ":ortools",
    python = "@python@",
    script = "roundtrip.py",
)

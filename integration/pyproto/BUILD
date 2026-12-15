load("@protobuf//bazel:py_proto_library.bzl", "py_proto_library")
load("@protobuf//bazel:proto_library.bzl", "proto_library")
load("@protobuf//bazel/toolchains:proto_lang_toolchain.bzl", "proto_lang_toolchain")
load("@rules_python//python:py_binary.bzl", "py_binary")
load("@rules_python//python:py_library.bzl", "py_library")
load("@rules_python//python:py_runtime.bzl", "py_runtime")
load("@rules_python//python:py_runtime_pair.bzl", "py_runtime_pair")
load("@rules_python//python:py_test.bzl", "py_test")
load(":roundtrip.bzl", "render", "roundtrip")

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

# The wheel and generated well-known types share the google namespace.
py_binary(
    name = "consumer",
    srcs = ["consumer.py"],
    deps = [":ortools"],
    legacy_create_init = False,
)

py_test(
    name = "consumer_test",
    srcs = ["consumer_test.py"],
    deps = [":ortools"],
    data = [":request"],
    legacy_create_init = False,
)

# The exec-configured tool needs a runnable shebang even in a Nix sandbox.
py_runtime(
    name = "nix",
    interpreter = ":python3",
    stub_shebang = "#!@python@",
    python_version = "PY3",
)

py_runtime_pair(name = "pair", py3_runtime = ":nix")

toolchain(
    name = "nix_python",
    toolchain = ":pair",
    toolchain_type = "@rules_python//python:toolchain_type",
)

py_binary(
    name = "roundtrip",
    srcs = ["roundtrip.py"],
    deps = [":ortools"],
    legacy_create_init = False,
)

render(name = "report", tool = ":roundtrip")

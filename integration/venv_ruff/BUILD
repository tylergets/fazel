load("//python/ruff:py_ruff_toolchain.bzl", "py_ruff_toolchain")
load(":tools.bzl", "lint", "runtime")

runtime(
    name = "nix_python",
    entrypoint = "tools/entrypoint.sh",
    python = "tools/python.sh",
    wrapper = "tools/venv_process_wrapper.py",
)

toolchain(
    name = "venv",
    toolchain = ":nix_python",
    toolchain_type = "//python/venv:toolchain_type",
)

py_ruff_toolchain(name = "ruff_impl", ruff_bin = "@ruff_linux//:ruff")

toolchain(
    name = "ruff",
    toolchain = ":ruff_impl",
    toolchain_type = "//python/ruff:toolchain_type",
)

lint(name = "lint", dep = "//worker")

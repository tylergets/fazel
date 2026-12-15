load("//python:defs.bzl", "py_library")
load(":index.bzl", "source_index")

genrule(
    name = "generate",
    outs = ["version.py"],
    cmd = "echo 'version = 1' > $@",
)

py_library(
    name = "checker",
    srcs = ["check.py", ":generate"],
    imports = [".", "vendor"],
    deps = [
        "//python/mypy/private:mypy_cache",
        "//python/mypy/private:mypy_paths",
        "//worker",
    ],
)

source_index(name = "index", dep = ":checker")

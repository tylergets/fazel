genrule(
    name = "build",
    srcs = ["//cross/lib:message"],
    outs = ["greeting"],
    cmd = "tr '[:lower:]' '[:upper:]' < $< > $@",
)

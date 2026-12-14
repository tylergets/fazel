filegroup(name = "nothing")

genrule(
    name = "build",
    srcs = [":nothing"],
    outs = ["empty"],
    cmd = "printf '%s' '$(SRCS)' > $@",
)

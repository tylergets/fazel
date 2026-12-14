genrule(
    name = "build",
    srcs = ["z.txt", "a.txt"],
    outs = ["joined"],
    cmd = "cat $(SRCS) > $@",
)

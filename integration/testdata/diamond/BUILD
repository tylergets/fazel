genrule(name = "seed", outs = ["base"], cmd = "printf 'base' > $@")

genrule(
    name = "left",
    srcs = [":seed"],
    outs = ["left.txt"],
    cmd = "(cat $<; echo '-L') > $@",
)

genrule(
    name = "right",
    srcs = [":base"],
    outs = ["right.txt"],
    cmd = "(cat $<; echo '-R') > $@",
)

genrule(
    name = "build",
    srcs = [":right", ":left"],
    outs = ["merged"],
    cmd = "cat $(SRCS) > $@",
)

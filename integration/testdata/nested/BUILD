genrule(
    name = "build",
    srcs = ["data/input.txt"],
    outs = ["sub/dir/result.txt"],
    cmd = "printf '%s\\n' $(SRCS) > $@; cat $< >> $@",
)

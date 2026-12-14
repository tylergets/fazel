genrule(
    name = "app",
    srcs = ["render.rb", "cli.rb"],
    outs = ["sitegen"],
    executable = True,
    cmd = "cat $(SRCS) > $@; chmod +x $@",
)

genrule(
    name = "build",
    srcs = [":app", "home.md"],
    outs = ["public/index.html"],
    cmd = "ruby $(SRCS) > $@",
)

genrule(
    name = "app",
    srcs = ["store.py", "cli.py"],
    outs = ["todo"],
    executable = True,
    cmd = "cat $(SRCS) > $@; chmod +x $@",
)

genrule(
    name = "build",
    srcs = [":app"],
    outs = ["tasks.txt"],
    cmd = """
        db="$$(mktemp)"
        trap 'rm -f "$$db"' EXIT
        python3 $< "$$db" add 'Get groceries'
        python3 $< "$$db" add 'Read book'
        python3 $< "$$db" done 1
        python3 $< "$$db" list > $@
    """,
)

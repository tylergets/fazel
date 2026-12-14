genrule(
    name = "manual",
    srcs = ["intro.txt", "usage.txt"],
    outs = ["manual.txt"],
    cmd = "cat $(SRCS) > $@",
)

genrule(
    name = "checksums",
    srcs = ["version", ":manual"],
    outs = ["SHA256SUMS"],
    cmd = """
        for file in $(SRCS); do
            (cd "$$(dirname "$$file")"; sha256sum "$$(basename "$$file")")
        done > $@
    """,
)

genrule(
    name = "build",
    srcs = ["pack.py", "version", ":manual", ":checksums"],
    outs = ["release.zip"],
    cmd = "python3 $(SRCS) > $@",
)

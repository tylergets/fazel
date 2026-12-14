"""Generate a standalone Bazel workspace with a sharded product catalog."""

import argparse
from pathlib import Path


def generate(workspace, departments):
    workspace.mkdir(parents=True, exist_ok=True)
    (workspace / "WORKSPACE").touch(exist_ok=True)
    catalog = workspace / "catalog"
    catalog.mkdir()
    bundles = []
    for department in range(departments):
        name = f"dept{department:04d}"
        package = catalog / name
        package.mkdir()
        (package / "category").write_text(f"{name}\n")
        products = []
        with (package / "BUILD").open("w") as build:
            for i in range(99):
                sku = department * 99 + i
                price = 100 + (sku * 37) % 9900
                products.append(f":p{i}")
                build.write(
                    f'genrule(name="p{i}", srcs=["category"], outs=["{i}.csv"], '
                    f'cmd="read dept < $<; echo sku{sku:06d},$$dept,{price} > $@")\n'
                )
            build.write(
                f'genrule(name="bundle", srcs={products!r}, outs=["bundle.csv"], '
                'cmd="cat $(SRCS) > $@", visibility=["//visibility:public"])\n'
            )
        bundles.append(f"//catalog/{name}:bundle")
    (catalog / "BUILD").write_text(
        f'genrule(name="build", srcs={bundles!r}, outs=["catalog.csv"], '
        'cmd="cat $(SRCS) > $@")\n'
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("workspace", type=Path)
    parser.add_argument("--departments", type=int, default=1000)
    args = parser.parse_args()
    if args.departments < 1:
        parser.error("--departments must be positive")
    generate(args.workspace, args.departments)

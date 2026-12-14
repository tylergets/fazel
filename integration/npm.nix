{ pkgs, download, vitestSDK, rulesJS }:

let
  inherit (pkgs) lib;
  lock = builtins.fromJSON (builtins.readFile ./vitest/package-lock.json);
  # rules_ts reads optionalDependencies from TypeScript's package.json
  # and extracts all native platforms before generating @npm_typescript.
  native = builtins.fromJSON (builtins.readFile ./typescript/package-lock.json);
  typescript = builtins.attrValues (removeAttrs native.packages [ "" ]);
  # npm can install one release at several depths. Fetch each distinct
  # tarball once, preserving multiple versions of the same package.
  selected = lib.filterAttrs (key: p:
    key != "" && builtins.elem "linux" (p.os or [ "linux" ])
    && builtins.elem "x64" (p.cpu or [ "x64" ])
    && builtins.elem "glibc" (p.libc or [ "glibc" ])) lock.packages;
  packages = lib.unique (lib.mapAttrsToList (key: p: {
    inherit (p) resolved version integrity;
    package = lib.last (lib.splitString "node_modules/" key);
  }) selected);
  # Bazel's default Linux platform leaves libc unconstrained. rules_js
  # therefore links both Rollup binaries for the pnpm test workspace.
  musl = lock.packages."node_modules/@rollup/rollup-linux-x64-musl";
  imports = lib.imap0 (i: p: p // { repo = "npm_${toString i}"; }) packages;
  # The lock also contains a second version under snapshot and utils.
  nested = lock.packages."node_modules/@vitest/snapshot/node_modules/@vitest/pretty-format";
  rollback = map (p: if p.package == "@vitest/pretty-format"
    then p // { inherit (nested) version integrity; } else p) imports;
  module = entries: pkgs.writeText "vitest-imports" ''
    npm = use_extension("@aspect_rules_js//npm:extensions.bzl", "npm")
    ${lib.concatMapStrings (p: ''
    npm.npm_import(
        name = "${p.repo}",
        package = "${p.package}",
        version = "${p.version}",
        integrity = "${p.integrity}",
        extra_build_content = 'exports_files(["package/package.json"])',
    )
    use_repo(npm, "${p.repo}")
    '') entries}
  '';
  build = lib.concatMapStrings (p: ''
    genrule(name = "${p.repo}_tar", srcs = ["@${p.repo}//:pkg"], outs = ["archives/${p.repo}.tgz"], cmd = "cp $< $@")
    genrule(name = "${p.repo}_json", srcs = ["@${p.repo}//:package/package.json"], outs = ["manifests/${p.repo}.json"], cmd = "cp $< $@")
    ${lib.optionalString (p.package == "vitest") ''
      genrule(name = "vitest_bins", srcs = ["@${p.repo}//:package_json.bzl"], outs = ["vitest_bins.bzl"], cmd = "cp $< $@")
    ''}
  '') imports;
in rec {
  # Direct and transitive packages of the selected upstream workspace
  # targets. The unmodified pnpm lock supplies the matching pins to Bazel.
  archives = map (p: download p.resolved p.integrity) (packages ++ typescript) ++ [
    (download musl.resolved musl.integrity)
    (download "https://registry.npmjs.org/oxfmt/-/oxfmt-0.83.0.tgz"
      "sha512-adO1lpcbDm74FxJyBCbVUmYGP7I2mNYk+7nph3lcKVgmRklELS3x2dXVB0Os/tVN3DxY/13bWqGaXxRcKismSA==")
    (download "https://registry.npmjs.org/tinypool/-/tinypool-2.2.0.tgz"
      "sha512-jBrmx4lYmaC9k/mgPbylxs7kBUxHtD8256up+HjLaDFfXScKJQyil+SWXSvhAtT7XHo+yTVlpB81PGmHP8oLSQ==")
    (download "https://registry.npmjs.org/@oxfmt/binding-linux-x64-gnu/-/binding-linux-x64-gnu-0.83.0.tgz"
      "sha512-KRyITNuZN+l3ESj5YChrfEwquNz8Zio3dAXk2/Xo3/MGPc10HVjVbGXAt1GETTHBHDboKHx0oWLluEx26i4AuQ==")
    (download "https://registry.npmjs.org/@oxfmt/binding-linux-x64-musl/-/binding-linux-x64-musl-0.83.0.tgz"
      "sha512-uJU8Qklp0ldgo3VPIqidR1aYSXuCGO42EVdu8BNkarB6gkPBgSW2rMgWRFHF0AbU/eq0ExjeV3VCdkm5UEkWWA==")
    (download "https://registry.npmjs.org/chalk/-/chalk-5.1.1.tgz"
      "sha512-OItMegkSDU3P7OJRWBbNRsQsL8SzgwlIGXSZRVfHCLBYrDgzYDuozwDMwvEDpiZdjr50tdOTbTzuubirtEozsg==")
    (download "https://registry.npmjs.org/@types/node/-/node-22.18.13.tgz"
      "sha512-Bo45YKIjnmFtv6I1TuC8AaHBbqXtIo+Om5fE4QiU1Tj8QR/qt+8O3BAtOimG5IFmwaWiPmB3Mv3jtYzBA4Us2A==")
    (download "https://registry.npmjs.org/undici-types/-/undici-types-6.21.0.tgz"
      "sha512-iwDZqg0QAGrg9Rav5H4n0M64c3mkR59cJ6wQp+7C4nI0gsmExaedaYLNO44eT4AtBBwjbTiGPMlt2Md0T9H9JQ==")
    (download "https://registry.npmjs.org/jsonpath-plus/-/jsonpath-plus-10.3.0.tgz"
      "sha512-8TNmfeTCk2Le33A3vRRwtuworG/L5RrgMvdjhKZxvyShO+mBu2fP50OWUjRLNtvw344DdDarFh9buFAZs5ujeA==")
    (download "https://registry.npmjs.org/@jsep-plugin/assignment/-/assignment-1.3.0.tgz"
      "sha512-VVgV+CXrhbMI3aSusQyclHkenWSAm95WaiKrMxRFam3JSUiIaQjoMIw2sEs/OX4XifnqeQUN4DYbJjlA8EfktQ==")
    (download "https://registry.npmjs.org/@jsep-plugin/regex/-/regex-1.0.4.tgz"
      "sha512-q7qL4Mgjs1vByCaTnDFcBnV9HS7GVPJX5vyVoCgZHNSC9rjwIlmbXG5sUuorR5ndfHAIlJ8pVStxvjXHbNvtUg==")
    (download "https://registry.npmjs.org/jsep/-/jsep-1.4.0.tgz"
      "sha512-B7qPcEVE3NVkmSJbaYxvv4cHkVW7DQsZz13pUMrfS8z8Q/BuShN+gcTXrUlPiGqM2/t/EEaI030bpxMqY8gMlw==")
    (download "https://registry.npmjs.org/typescript/-/typescript-5.8.2.tgz"
      "sha512-aJn6wq13/afZp/jT9QZmwEjDqqvSGp1VT5GVg+f/t6/oVyrgXM6BY1h9BRh/O5p3PlUPAe+WuiEZOmb/49RqoQ==")
    (download "https://registry.npmjs.org/typescript/-/typescript-5.6.3.tgz"
      "sha512-hjcS1mhfuyi4WW8IWtjP7brDrG2cuDZukyrYrSauoXGNgx0S7zceP07adYkJycEr56BOUTNPzbInooiN3fn1qw==")
  ];
  # Translate the upstream monorepo's complete lockfile. Only request the
  # hub's exported root files; linking packages is a separate build step.
  pnpmSrc = pkgs.runCommand "fazel-rules-js-pnpm" {} ''
    mkdir "$out"
    cd "$out"
    tar -xzf ${rulesJS} --strip-components=1 rules_js-3.6.1/{pnpm-lock.yaml,pnpm-workspace.yaml,package.json}
    cp ${vitestSDK}/bash.patch .
    cat ${vitestSDK}/MODULE.base - > MODULE.bazel <<'EOF'
    npm = use_extension("@aspect_rules_js//npm:extensions.bzl", "npm")
    npm.npm_translate_lock(name = "npm", pnpm_lock = "//:pnpm-lock.yaml")
    use_repo(npm, "npm")
    EOF
    cat > BUILD <<'EOF'
    exports_files(["bash.patch", "pnpm-lock.yaml", "package.json", "pnpm-workspace.yaml"])
    genrule(name = "bindings", srcs = ["@npm//:defs.bzl"], outs = ["defs.bzl"], cmd = "cp $< $@")
    ${lib.concatMapStrings (name: ''
      genrule(
          name = "copy_${name}",
          srcs = ["@npm//:${name}/resolved.json"],
          outs = ["deps/${name}/resolved.json"],
          cmd = "cp $< $@",
      )
    '') [ "@bazel/runfiles" "@types/node" "chalk" "circles" "google-closure-compiler" "jsonpath-plus" "typescript" ]}
    EOF
  '';
  # Load the generated definitions (and their transitive link repositories)
  # and query both dependency sets for every importer in this lockfile.
  linksSrc = pkgs.runCommand "fazel-rules-js-links" {} ''
    mkdir "$out"
    cd "$out"
    cp ${pnpmSrc}/* .
    rm BUILD
    cat > BUILD <<'EOF'
    load("@npm//:defs.bzl", "npm_link_targets")

    IMPORTERS = [
        "",
        "js/private/coverage/bundle",
        "js/private/devserver/src",
        "js/private/test/image",
        "js/private/test/image-fixture-a",
        "js/private/test/image-fixture-d",
        "js/private/test/image/platform_deps",
        "js/private/test/js_run_devserver",
        "js/private/test/node-patches",
        "js/private/worker/src",
        "npm/private/lifecycle",
        "npm/private/test",
        "npm/private/test/npm_package",
        "npm/private/test/subs",
    ]

    genrule(
        name = "links",
        outs = ["links.json"],
        cmd = "echo '%s' > $@" % json.encode({
            pkg: {
                "dev": npm_link_targets(package = pkg, prod = False),
                "prod": npm_link_targets(package = pkg, dev = False),
            }
            for pkg in IMPORTERS
        }),
    )
    EOF
    cat ${pnpmSrc}/BUILD >> BUILD
  '';
  linkedSrc = pkgs.runCommand "fazel-rules-js-linked" {} ''
    mkdir "$out"
    cd "$out"
    cp ${pnpmSrc}/{bash.patch,package.json,pnpm-lock.yaml,pnpm-workspace.yaml} .
    cp ${vitestSDK}/MODULE.bazel .
    cat > BUILD <<'EOF'
    load("@npm//:defs.bzl", "npm_link_all_packages")
    exports_files(["bash.patch", "pnpm-lock.yaml", "package.json", "pnpm-workspace.yaml"])
    npm_link_all_packages()
    genrule(
        name = "compile",
        srcs = ["app.ts", ":node_modules/typescript", ":node_modules/@types/node"],
        outs = ["app.js"],
        cmd = "node $(BINDIR)/node_modules/typescript/bin/tsc --strict --target es2022 --module commonjs --typeRoots $(BINDIR)/node_modules/@types --types node --outDir $(@D) $(location app.ts)",
    )
    genrule(
        name = "report",
        srcs = [":compile", ":node_modules/chalk", ":node_modules/jsonpath-plus"],
        outs = ["result.txt"],
        cmd = "node $(location :compile) > $@",
    )
    EOF
    cat > app.ts <<'EOF'
    const { JSONPath } = require("jsonpath-plus");
    const chalk = require("chalk").default;
    const rows: { score: number }[] = [{ score: 4 }, { score: 9 }];
    const scores: number[] = JSONPath({ path: "$[?(@.score > 5)].score", json: rows });
    process.stdout.write(chalk.green(scores.join(",")) + "\n");
    EOF
  '';
  src = pkgs.runCommand "fazel-vitest-imports" {} ''
    mkdir "$out"
    cd "$out"
    cp ${vitestSDK}/bash.patch .
    cat ${vitestSDK}/MODULE.base ${module imports} > MODULE.bazel
    cat ${vitestSDK}/MODULE.base ${module rollback} > MODULE.rollback
    cat > BUILD <<'EOF'
    exports_files(["bash.patch"])
    ${build}
    EOF
  '';
}

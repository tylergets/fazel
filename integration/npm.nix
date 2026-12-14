{ pkgs, download, vitestSDK, rulesJS }:

let
  inherit (pkgs) lib;
  lock = builtins.fromJSON (builtins.readFile ./vitest/package-lock.json);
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
  archives = map (p: download p.resolved p.integrity) packages;
  # Translate the upstream monorepo's complete lockfile. Only request the
  # hub's exported root files; linking packages is a separate build step.
  pnpmSrc = pkgs.runCommand "fazel-rules-js-pnpm" {} ''
    mkdir "$out"
    cd "$out"
    tar -xzf ${rulesJS} --strip-components=1 rules_js-3.6.1/{pnpm-lock.yaml,pnpm-workspace.yaml,package.json}
    cp ${vitestSDK}/bash.patch .
    cat ${vitestSDK}/MODULE.bazel - > MODULE.bazel <<'EOF'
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
  src = pkgs.runCommand "fazel-vitest-imports" {} ''
    mkdir "$out"
    cd "$out"
    cp ${vitestSDK}/bash.patch .
    cat ${vitestSDK}/MODULE.bazel ${module imports} > MODULE.bazel
    cat ${vitestSDK}/MODULE.bazel ${module rollback} > MODULE.rollback
    cat > BUILD <<'EOF'
    exports_files(["bash.patch"])
    ${build}
    EOF
  '';
}

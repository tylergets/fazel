{ pkgs, download, vitestSDK }:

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
in {
  archives = map (p: download p.resolved p.integrity) packages;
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

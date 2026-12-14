{ pkgs, vitest ? false, upstreamNode ? false }:

let
  wrapper = if vitest then "node_bin/node" else "node_wrapper.sh";
  tools = if vitest then "nix_tools" else ".";
in

# Test execution inside the Nix sandbox needs a Nix-linked Node binary.
# The SDK build variant leaves both upstream toolchains intact.
pkgs.runCommand "fazel-rules-js" {} (''
  mkdir -p "$out/src"
  cd "$out"
  cat > MODULE.bazel <<'EOF'
  module(name = "demo")
  ${if vitest then ''
  bazel_dep(name = "rules_nodejs", version = "6.7.7")
  bazel_dep(name = "bazel_lib", version = "3.7.0", repo_name = "libtools")
  bazel_dep(name = "aspect_rules_js", version = "3.6.0")
  bazel_dep(name = "aspect_bazel_lib", version = "2.22.5")
  bazel_dep(name = "protobuf", version = "36.2")
  bazel_dep(name = "rules_python", version = "2.5.2")
  ${pkgs.lib.optionalString (!upstreamNode) ''
  bazel_dep(name = "nix_tools")
  local_path_override(module_name = "nix_tools", path = "nix_tools")
  node = use_extension("@rules_nodejs//nodejs:extensions.bzl", "node")
  override_repo(node, nodejs_linux_amd64 = "nix_tools")
  ''}
  tools = use_extension("@libtools//lib:extensions.bzl", "toolchains")
  tools.coreutils(version = "0.5.0")
  '' else ''
  bazel_dep(name = "aspect_rules_js", version = "2.1.1")
  bazel_dep(name = "aspect_bazel_lib", version = "2.8.1", repo_name = "libtools")
  bazel_dep(name = "rules_nodejs", version = "6.3.0")
  register_toolchains("//:copy_tool", "//:node_tool")
  ''}
  single_version_override(
      module_name = "aspect_rules_js",
      version = "${if vitest then "3.6.1" else "2.2.0"}",
      patches = ["//:bash.patch"],
      patch_strip = 1,
  )
  EOF
  cat > bash.patch <<'EOF'
  diff --git a/js/private/js_binary.sh.tpl b/js/private/js_binary.sh.tpl
  --- a/js/private/js_binary.sh.tpl
  +++ b/js/private/js_binary.sh.tpl
  @@ -1 +1 @@
  -#!/usr/bin/env bash
  +#!${pkgs.bash}/bin/bash
  diff --git a/js/private/${wrapper} b/js/private/${wrapper}
  --- a/js/private/${wrapper}
  +++ b/js/private/${wrapper}
  @@ -1 +1 @@
  -#!/usr/bin/env bash
  +#!${pkgs.bash}/bin/bash
  EOF
  cat > BUILD <<'EOF'
  load("@aspect_rules_js//js:defs.bzl", "js_library", "js_test")
  ${pkgs.lib.optionalString vitest ''
  load("@npm//:defs.bzl", "npm_link_all_packages")
  load("//tools/test:defs.bzl", "vitest_test")
  ''}
  EOF
  ${pkgs.lib.optionalString (!upstreamNode) ''
  ${pkgs.lib.optionalString vitest ''
  mkdir nix_tools
  cat > nix_tools/MODULE.bazel <<'EOF'
  module(name = "nix_tools")
  bazel_dep(name = "rules_nodejs", version = "6.7.7")
  EOF
  ''}
  cat >> ${tools}/BUILD <<'EOF'
  load("@rules_nodejs//nodejs:toolchain.bzl", "nodejs_toolchain")
  ${pkgs.lib.optionalString (!vitest) ''load("@libtools//lib/private:coreutils_toolchain.bzl", "coreutils_toolchain")''}
  nodejs_toolchain(name = "toolchain", node_path = "${pkgs.nodejs}/bin/node", npm = "npm", visibility = ["//visibility:public"])
  ${pkgs.lib.optionalString (!vitest) ''
  coreutils_toolchain(name = "coreutils_toolchain", binary = "coreutils", visibility = ["//visibility:public"])
  toolchain(name = "node_tool", toolchain = ":toolchain", toolchain_type = "@rules_nodejs//nodejs:toolchain_type")
  toolchain(name = "copy_tool", toolchain = ":coreutils_toolchain", toolchain_type = "@libtools//lib:coreutils_toolchain_type")
  ''}
  EOF
  ${pkgs.lib.optionalString (!vitest) ''
  cat > coreutils <<'EOF'
  #!${pkgs.bash}/bin/bash
  exec ${pkgs.coreutils}/bin/"$@"
  EOF
  chmod +x coreutils
  ''}
  cat > ${tools}/npm <<'EOF'
  #!${pkgs.bash}/bin/bash
  exec ${pkgs.nodejs}/bin/npm "$@"
  EOF
  chmod +x ${tools}/npm
  ''}
  cat >> BUILD <<'EOF'
  exports_files(["bash.patch"])
  js_library(name = "lib", srcs = ["src/total.js"])
  EOF
  echo 'module.exports = (items) => items.reduce((sum, n) => sum + n, 0);' > src/total.js
'' + (if vitest then ''
  # The import-only benchmarks reuse this module before lock translation.
  cp MODULE.bazel MODULE.base
  cat >> MODULE.bazel <<'EOF'
  npm = use_extension("@aspect_rules_js//npm:extensions.bzl", "npm")
  npm.npm_translate_lock(name = "npm", pnpm_lock = "//:pnpm-lock.yaml")
  use_repo(npm, "npm")
  bazel_dep(name = "tar.bzl", version = "0.10.4")
  tar_tools = use_extension("@tar.bzl//tar:extensions.bzl", "toolchains")
  use_repo(tar_tools, "bsd_tar_toolchains")
  register_toolchains("@bsd_tar_toolchains//:all")
  EOF
  cp ${./vitest/package.json} package.json
  cp ${./vitest/pnpm-lock.yaml} pnpm-lock.yaml
  # esbuild's platform package supplies its binary directly.
  cat > pnpm-workspace.yaml <<'EOF'
  allowBuilds:
    esbuild: false
  EOF
  cat >> BUILD <<'EOF'
  exports_files(["pnpm-lock.yaml", "pnpm-workspace.yaml", "package.json", "run.mjs"])
  npm_link_all_packages()
  EOF
  echo 'import "./node_modules/vitest/dist/cli.js";' > run.mjs
  mkdir -p tools/test
  touch tools/test/BUILD
  cat > tools/test/defs.bzl <<'EOF'
  load("@aspect_rules_js//js:defs.bzl", "js_test")

  def _vitest_test(name, visibility, src, data, extra_args):
      js_test(
          name = name,
          visibility = visibility,
          entry_point = "run.mjs",
          data = data + [src],
          args = ["run", "--globals"] + extra_args + [src.name],
      )

  vitest_test = macro(
      implementation = _vitest_test,
      attrs = {
          "src": attr.label(mandatory = True, allow_single_file = True, configurable = False),
          "data": attr.label_list(),
          "extra_args": attr.string_list(default = ["--no-file-parallelism", "--maxWorkers=1", "--no-cache"]),
      },
  )
  EOF
  for i in {0..7}; do
    cat >> BUILD <<EOF
  vitest_test(
      name = "vitest_$i",
      src = "case$i.test.js",
      data = [":lib", ":node_modules/vitest"],
  )
  EOF
    cat > "case$i.test.js" <<EOF
  const total = require("./src/total.js");
  test("total $i", () => expect(total([$i, 7])).toBe($((i + 7))));
  EOF
  done
'' else ''
  cat >> BUILD <<'EOF'
  js_test(name = "checks", entry_point = "checks.js", data = [":lib", "items.json"], args = ["42"], size = "small")
  js_test(name = "empty", entry_point = "checks.js", data = [":lib", "items.json"], args = ["0"], size = "small")
  EOF
  echo '{"42":[13,29],"0":[]}' > items.json
  cat > checks.js <<'EOF'
  const assert = require("node:assert/strict");
  const total = require("./src/total.js");
  const expected = process.argv[2];
  assert.equal(total(require("./items.json")[expected]), Number(expected));
  console.log("total:", expected);
  EOF
''))

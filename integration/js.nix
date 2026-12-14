{ pkgs, vitest ? false }:

let
  runner = pkgs.importNpmLock.buildNodeModules {
    npmRoot = ./vitest;
    inherit (pkgs) nodejs;
  };
  wrapper = if vitest then "node_bin/node" else "node_wrapper.sh";
  tools = if vitest then "nix_tools" else ".";
in

# Register Nix tools with the upstream rules rather than downloading a
# second Node.js SDK. The Nix build sandbox has no /usr/bin/env.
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
  bazel_dep(name = "nix_tools")
  local_path_override(module_name = "nix_tools", path = "nix_tools")
  # Keep the upstream extensions and platform registrations; replace only
  # the matching Linux SDK repositories with the offline Nix executables.
  node = use_extension("@rules_nodejs//nodejs:extensions.bzl", "node")
  override_repo(node, nodejs_linux_amd64 = "nix_tools")
  tools = use_extension("@libtools//lib:extensions.bzl", "toolchains")
  override_repo(tools, coreutils_linux_amd64 = "nix_tools")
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
  EOF
  ${pkgs.lib.optionalString vitest ''
  mkdir nix_tools
  cat > nix_tools/MODULE.bazel <<'EOF'
  module(name = "nix_tools")
  bazel_dep(name = "bazel_lib", version = "3.7.0", repo_name = "libtools")
  bazel_dep(name = "rules_nodejs", version = "6.7.7")
  EOF
  ''}
  cat >> ${tools}/BUILD <<'EOF'
  load("@rules_nodejs//nodejs:toolchain.bzl", "nodejs_toolchain")
  load("@libtools//lib/private:coreutils_toolchain.bzl", "coreutils_toolchain")

  nodejs_toolchain(name = "toolchain", node_path = "${pkgs.nodejs}/bin/node", npm = "npm", visibility = ["//visibility:public"])
  coreutils_toolchain(name = "coreutils_toolchain", binary = "coreutils", visibility = ["//visibility:public"])
  ${pkgs.lib.optionalString (!vitest) ''
  toolchain(name = "node_tool", toolchain = ":toolchain", toolchain_type = "@rules_nodejs//nodejs:toolchain_type")
  toolchain(name = "copy_tool", toolchain = ":coreutils_toolchain", toolchain_type = "@libtools//lib:coreutils_toolchain_type")
  ''}
  EOF
  cat > ${tools}/coreutils <<'EOF'
  #!${pkgs.bash}/bin/bash
  exec ${pkgs.coreutils}/bin/"$@"
  EOF
  cat > ${tools}/npm <<'EOF'
  #!${pkgs.bash}/bin/bash
  exec ${pkgs.nodejs}/bin/npm "$@"
  EOF
  chmod +x ${tools}/{coreutils,npm}
  cat >> BUILD <<'EOF'
  exports_files(["bash.patch"])
  js_library(name = "lib", srcs = ["src/total.js"])
  EOF
  echo 'module.exports = (items) => items.reduce((sum, n) => sum + n, 0);' > src/total.js
'' + (if vitest then ''
  echo 'import "file://${runner}/node_modules/vitest/dist/cli.js";' > run.mjs
  for i in {0..7}; do
    cat >> BUILD <<EOF
  js_test(
      name = "vitest_$i",
      entry_point = "run.mjs",
      data = [":lib", "case$i.test.js"],
      args = ["run", "--globals", "--no-file-parallelism", "--maxWorkers=1", "--no-cache", "case$i.test.js"],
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

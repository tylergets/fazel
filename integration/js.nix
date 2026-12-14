{ pkgs }:

# Register Nix tools with the upstream rules rather than downloading a
# second Node.js SDK. The Nix build sandbox has no /usr/bin/env.
pkgs.runCommand "fazel-rules-js" {} ''
  mkdir -p "$out/src"
  cd "$out"
  cat > MODULE.bazel <<'EOF'
  module(name = "demo")
  bazel_dep(name = "aspect_rules_js", version = "2.1.1")
  bazel_dep(name = "aspect_bazel_lib", version = "2.8.1", repo_name = "libtools")
  bazel_dep(name = "rules_nodejs", version = "6.3.0")
  single_version_override(
      module_name = "aspect_rules_js",
      version = "2.2.0",
      patches = ["//:bash.patch"],
      patch_strip = 1,
  )
  register_toolchains("//:copy_tool", "//:node_tool")
  EOF
  cat > bash.patch <<'EOF'
  diff --git a/js/private/js_binary.sh.tpl b/js/private/js_binary.sh.tpl
  --- a/js/private/js_binary.sh.tpl
  +++ b/js/private/js_binary.sh.tpl
  @@ -1 +1 @@
  -#!/usr/bin/env bash
  +#!${pkgs.bash}/bin/bash
  diff --git a/js/private/node_wrapper.sh b/js/private/node_wrapper.sh
  --- a/js/private/node_wrapper.sh
  +++ b/js/private/node_wrapper.sh
  @@ -1 +1 @@
  -#!/usr/bin/env bash
  +#!${pkgs.bash}/bin/bash
  EOF
  cat > BUILD <<'EOF'
  load("@aspect_rules_js//js:defs.bzl", "js_library", "js_test")
  load("@rules_nodejs//nodejs:toolchain.bzl", "nodejs_toolchain")
  load("@libtools//lib/private:coreutils_toolchain.bzl", "coreutils_toolchain")

  exports_files(["bash.patch"])
  nodejs_toolchain(name = "node", node_path = "${pkgs.nodejs}/bin/node", npm = "npm")
  toolchain(name = "node_tool", toolchain = ":node", toolchain_type = "@rules_nodejs//nodejs:toolchain_type")
  coreutils_toolchain(name = "core", binary = "coreutils")
  toolchain(name = "copy_tool", toolchain = ":core", toolchain_type = "@libtools//lib:coreutils_toolchain_type")

  js_library(name = "lib", srcs = ["src/total.js"])
  js_test(name = "checks", entry_point = "checks.js", data = [":lib", "items.json"], args = ["42"], size = "small")
  js_test(name = "empty", entry_point = "checks.js", data = [":lib", "items.json"], args = ["0"], size = "small")
  EOF
  cat > coreutils <<'EOF'
  #!${pkgs.bash}/bin/bash
  exec ${pkgs.coreutils}/bin/"$@"
  EOF
  cat > npm <<'EOF'
  #!${pkgs.bash}/bin/bash
  exec ${pkgs.nodejs}/bin/npm "$@"
  EOF
  chmod +x coreutils npm
  echo 'module.exports = (items) => items.reduce((sum, n) => sum + n, 0);' > src/total.js
  echo '{"42":[13,29],"0":[]}' > items.json
  cat > checks.js <<'EOF'
  const assert = require("node:assert/strict");
  const total = require("./src/total.js");
  const expected = process.argv[2];
  assert.equal(total(require("./items.json")[expected]), Number(expected));
  console.log("total:", expected);
  EOF
''

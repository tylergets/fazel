{
  description = "Fazel and its Bazel compatibility suite";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/f13cc2263db2091fb4650f8029eb334455cbde33";
  inputs.re2 = { url = "github:google/re2/2022-06-01"; flake = false; };
  inputs.brotli = { url = "github:google/brotli/v1.1.0"; flake = false; };
  inputs.flatbuffers = { url = "github:google/flatbuffers/v1.11.0"; flake = false; };
  inputs.skylib = { url = "github:bazelbuild/bazel-skylib/1.4.2"; flake = false; };
  inputs.bazelSrc = { url = "github:bazelbuild/bazel/7.6.0"; flake = false; };
  inputs.rulesNode = { url = "github:bazel-contrib/rules_nodejs/v6.3.3"; flake = false; };
  inputs.examples = { url = "github:bazelbuild/examples/c511c5d8659148c4d6ef715f24864c90cc25a6ab"; flake = false; };

  outputs = { nixpkgs, re2, brotli, flatbuffers, skylib, bazelSrc, rulesNode, examples, ... }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
      tools = with pkgs; [ bash coreutils python3 nodejs ruby stdenv.cc binutils gnused gnugrep gawk findutils ];
      testTools = with pkgs; [ bazel git ] ++ tools;
      toolPath = pkgs.lib.makeBinPath tools;
      # Nixpkgs rewrites the shebang in Bazel-generated shell scripts to
      # this Bash wrapper. Depend on the wrapper, not the Bazel executable.
      scriptBash = pkgs.lib.findSingle (x: x.name == "bash")
        (throw "missing Bazel script shell") (throw "ambiguous Bazel script shell") pkgs.bazel.buildInputs;
      # Bazel's default WORKSPACE toolchains need these archives even for
      # dependency-free C/C++ projects. Keep Nix checks fully offline.
      archive = name: version: hash:
        let file = "${name}-${version}.tar.gz"; in {
          name = file;
          path = pkgs.fetchurl {
            url = "https://github.com/bazelbuild/${name}/releases/download/${version}/${file}";
            inherit hash;
          };
        };
      distdir = pkgs.linkFarm "bazel-7-distdir" [
        (archive "bazel-skylib" "1.6.1" "sha256-nziIakBUjG6WwQa3UvJCEw7hGqoGila6flb0UR8z5PI=")
        (archive "rules_cc" "0.0.9" "sha256-IDeHW5pEVtzkp50RKorohbvEqtlo5lh9ym5k86CQDN8=")
        (archive "rules_python" "0.24.0" "sha256-CoADsEQpTXhArH2dc+7wXWzraC11FngaTsYu6zRwJXg=")
      ];
      # Isolate packages whose parent workspaces register unrelated SDKs.
      # Copy the upstream BUILD files, macros and sources without edits.
      packageTree = name: src: paths: pkgs.runCommand name {} ''
        mkdir "$out"
        cd ${src}
        cp -R --parents ${pkgs.lib.escapeShellArgs paths} "$out/"
        grep '^workspace(name = "[^"]*")$' WORKSPACE > "$out/WORKSPACE" || touch "$out/WORKSPACE"
      '';
      env = {
        CGO_ENABLED = "0";
        BAZEL_SH = "${pkgs.bash}/bin/bash";
        BAZEL_DISTDIR = "${distdir}";
        FAZEL_TOOL_PATH = toolPath;
        FAZEL_SCRIPT_SHELL = "${scriptBash}/bin/bash";
        RE2_SRC = "${re2}";
        BROTLI_SRC = "${brotli}";
        FLATBUFFERS_SRC = packageTree "flatbuffers-generator" flatbuffers [ "BUILD" "build_defs.bzl" "include" "src" "tests" "grpc" ];
        SKYLIB_SRC = packageTree "skylib-template" skylib [ "lib" "rules" "tests/expand_template" ];
        BAZEL_SRC = packageTree "bazel-runfiles" bazelSrc [ "tools/cpp/runfiles" ];
        RULES_NODE_SRC = packageTree "node-runfiles" rulesNode [ "packages/runfiles/test" ];
        EXAMPLES_SRC = packageTree "bazel-rule-examples" "${examples}/rules" [ "actions_write" "implicit_output" "predeclared_outputs" "shell_command" ];
        # run_shell defaults to use_default_shell_env=False, bypassing --action_env.
        EXAMPLES_SHELL = pkgs.writeShellScript "examples-bash" ''
          export PATH=${toolPath}
          exec ${pkgs.bash}/bin/bash "$@"
        '';
      };
      fazel = pkgs.buildGoModule {
        pname = "fazel";
        version = "0.1.0";
        src = ./.;
        vendorHash = "sha256-nyHyR8Z6MoK4jVuK8JRGJd8Jz1FKkXzcf089yp1vbHo=";
        inherit env;
        subPackages = [ "cmd/fazel" ];
        nativeBuildInputs = [ pkgs.makeWrapper ];
        nativeCheckInputs = testTools;
        checkPhase = ''
          runHook preCheck
          export HOME="$TMPDIR"
          go test -count=1 -v ./...
          runHook postCheck
        '';
        postInstall = ''
          wrapProgram "$out/bin/fazel" --set FAZEL_TOOL_PATH "${toolPath}" \
            --set FAZEL_SCRIPT_SHELL "${env.FAZEL_SCRIPT_SHELL}"
        '';
        meta.mainProgram = "fazel";
      };
    in {
      packages.${system}.default = fazel;
      checks.${system}.bazel-compatibility = fazel;
      devShells.${system}.default = pkgs.mkShellNoCC {
        packages = [ pkgs.go ] ++ testTools;
        inherit env;
      };
    };
}

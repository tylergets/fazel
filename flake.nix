{
  description = "Fazel and its Bazel compatibility suite";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/f13cc2263db2091fb4650f8029eb334455cbde33";
  inputs.re2 = { url = "github:google/re2/2022-06-01"; flake = false; };
  inputs.brotli = { url = "github:google/brotli/v1.1.0"; flake = false; };

  outputs = { nixpkgs, re2, brotli, ... }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
      tools = with pkgs; [ bash coreutils python3 nodejs ruby stdenv.cc binutils gnused gnugrep gawk findutils ];
      testTools = with pkgs; [ bazel git ] ++ tools;
      toolPath = pkgs.lib.makeBinPath tools;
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
      env = {
        CGO_ENABLED = "0";
        BAZEL_SH = "${pkgs.bash}/bin/bash";
        BAZEL_DISTDIR = "${distdir}";
        FAZEL_TOOL_PATH = toolPath;
        RE2_SRC = "${re2}";
        BROTLI_SRC = "${brotli}";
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
          wrapProgram "$out/bin/fazel" --set FAZEL_TOOL_PATH "${toolPath}"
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

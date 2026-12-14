{
  description = "Fazel and its Bazel compatibility suite";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/f13cc2263db2091fb4650f8029eb334455cbde33";

  outputs = { nixpkgs, ... }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
      tools = with pkgs; [ bash coreutils python3 nodejs ruby ];
      testTools = with pkgs; [ bazel git ] ++ tools;
      toolPath = pkgs.lib.makeBinPath tools;
      env = {
        CGO_ENABLED = "0";
        BAZEL_SH = "${pkgs.bash}/bin/bash";
        FAZEL_TOOL_PATH = toolPath;
      };
      fazel = pkgs.buildGoModule {
        pname = "fazel";
        version = "0.1.0";
        src = ./.;
        vendorHash = "sha256-Dj4nkBhdthG8bIqBVPnFz8JyjsN5VeZ7v6wFt4hkqoY=";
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

{
  description = "Fazel and its Bazel compatibility suite";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/f13cc2263db2091fb4650f8029eb334455cbde33";
  inputs.re2 = { url = "github:google/re2/2022-06-01"; flake = false; };
  inputs.re2Modules = { url = "github:google/re2/2023-09-01"; flake = false; };
  inputs.brotli = { url = "github:google/brotli/v1.1.0"; flake = false; };
  inputs.doubleConversion = { url = "github:google/double-conversion/v3.3.0"; flake = false; };
  inputs.flatbuffers = { url = "github:google/flatbuffers/v1.11.0"; flake = false; };
  inputs.ortools = { url = "github:google/or-tools/v9.11"; flake = false; };
  inputs.skylib = { url = "github:bazelbuild/bazel-skylib/1.4.2"; flake = false; };
  inputs.bazelSrc = { url = "github:bazelbuild/bazel/7.6.0"; flake = false; };
  inputs.rulesNode = { url = "github:bazel-contrib/rules_nodejs/v6.3.3"; flake = false; };
  inputs.examples = { url = "github:bazelbuild/examples/c511c5d8659148c4d6ef715f24864c90cc25a6ab"; flake = false; };
  inputs.generators = { url = "github:bazelbuild/examples/b3cd1925b9623075a53a45cb82fc4df045d64275"; flake = false; };
  inputs.registry = { url = "github:bazelbuild/bazel-central-registry/52258e339a068ee1afc4e65d6ef4a8303c8a55d9"; flake = false; };

  outputs = { nixpkgs, re2, re2Modules, brotli, doubleConversion, flatbuffers, ortools, skylib, bazelSrc, rulesNode, examples, generators, registry, ... }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
      tools = with pkgs; [ bash coreutils python3 nodejs ruby stdenv.cc binutils gnused gnugrep gawk findutils patch getent gnutar xz gzip bzip2 zstd ];
      # Stock igzip treats non-gzip bytes after a member as EOF. Require
      # complete consumption, like Go's gzip.Reader, even on concatenated input.
      strictIgzip = pkgs.runCommandCC "fazel-igzip" { buildInputs = [ pkgs.isa-l ]; } ''
        substitute ${pkgs.isa-l.src}/programs/igzip_cli.c igzip.c \
          --replace-fail 'if (state.block_state != ISAL_BLOCK_FINISH)' \
            'if (state.block_state != ISAL_BLOCK_FINISH || state.avail_in != 0)'
        mkdir -p "$out/bin"
        $CC -O2 -I${pkgs.isa-l}/include/isa-l igzip.c -lisal -o "$out/bin/fazel-igzip"
        install -Dm644 ${pkgs.isa-l.src}/LICENSE "$out/share/doc/fazel-igzip/LICENSE"
      '';
      testTools = with pkgs; [ bazel git strictIgzip ] ++ tools;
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
      download = url: hash: { name = baseNameOf url; path = pkgs.fetchurl { inherit url hash; }; };
      # Bazel resolves its built-in toolchains through the registry in module mode.
      moduleArchive = module:
        let source = builtins.fromJSON (builtins.readFile "${registry}/modules/${module}/source.json");
        in download source.url source.integrity;
      workspaceArchive = name: version:
        let source = builtins.fromJSON (builtins.readFile "${registry}/modules/${name}/${version}/source.json");
        in ''
          http_archive(
              name = "${name}",
              urls = ["${source.url}"],
              strip_prefix = "${source.strip_prefix or ""}",
              integrity = "${source.integrity}",
          )
        '';
      # rules_java 7.11.1's remote_java_tools extension, shared with Bazel.
      javaArchive = download "https://mirror.bazel.build/bazel_java_tools/releases/java/v13.8/java_tools-v13.8.zip"
        "sha256-IkKH7ytYF5U5LL2LG59DBtEau5W7pB6nKBDMnHhypfg=";
      javaTools = pkgs.runCommand "fazel-java-tools-13.8" {} ''
        # Keep the upstream BUILD files and C++ sources for ijar_cc_binary.
        ${pkgs.unzip}/bin/unzip -q ${javaArchive.path} -d "$out"
      '';
      # Bazel 9 loads registrations from the entire module graph, including
      # language toolchains that aren't selected by js_test.
      bazel9Modules = [
        "aspect_tools_telemetry/0.5.2"
        "rules_distroless/0.9.4"
        "rules_img/0.3.28" "package_metadata/0.0.10" "rules_runfiles_group/0.1.0" "sha256.bzl/0.0.1"
        "aspect_rules_lint/2.9.1" "jq.bzl/0.6.0" "diff.bzl/0.5.1"
        "rules_buf/0.5.2" "rules_buf/0.6.1"
        "rules_swift/3.1.2"
        "aspect_rules_ts/3.9.2"
        "buildifier_prebuilt/10.3.0.1"
        "rules_multitool/1.11.1"
        "bazel_env.bzl/0.11.1"
        "aspect_rules_js/3.6.1" "bazel_lib/3.7.0" "rules_nodejs/6.7.7"
        "tar.bzl/0.10.4" "hermetic_launcher/0.0.17" "bazel_skylib/1.9.2"
        "protobuf/36.2" "bazel_features/1.55.0" "rules_cc/0.2.18" "platforms/1.1.0"
        "rules_shell/0.6.1" "rules_python/2.5.2" "rules_java/9.3.0"
        "rules_venv/0.40.0" "rules_shell/0.10.0" "rules_batch/0.1.1"
        "llvm/0.8.27" "rules_cc/0.2.30" "rules_go/0.62.0" "apple_support/2.9.1"
        "rules_rs/0.0.111" "rules_go/0.65.0" "gazelle/0.51.3"
        "gazelle/0.55.0" "apple_support/2.11.0"
        "rules_tf/0.0.10"
        "apple_support/2.5.2" "rules_license/1.0.0" "aspect_bazel_lib/2.22.5"
        "jq.bzl/0.4.0" "yq.bzl/0.3.4" "rules_kotlin/2.3.20" "rules_rust/0.69.0"
        "rules_go/0.59.0" "rules_android/0.7.1" "toml.bzl/0.4.1" "package_metadata/0.0.7"
      ];
      # These registry archives are all called src.tar.gz. Give Bazel
      # separate --distdir entries and Fazel the same module/version paths.
      scopedModules = [ "rules_coreutils/1.0.2" "ape/1.0.1" "toolchain_utils/1.0.2" "download_utils/1.0.1" ];
      scopedArchive = module:
        let archive = moduleArchive module;
        in archive // { name = "modules/${module}/${archive.name}"; };
      launcherRelease = "https://github.com/hermeticbuild/hermetic-launcher/releases/download/binaries-20261025";
      vitestSDK = import ./integration/js.nix { inherit pkgs; vitest = true; upstreamNode = true; };
      npm = import ./integration/npm.nix {
        inherit pkgs download vitestSDK;
        rulesJS = (moduleArchive "aspect_rules_js/3.6.1").path;
      };
      protoc36 = download "https://github.com/protocolbuffers/protobuf/releases/download/v36.2/protoc-36.2-linux-x86_64.zip"
        "sha256-Eh9sev4dTQ4+pqq5QyA4WZJQE0y/RHTLEWfSx97NQng=";
      jammy = "https://snapshot.ubuntu.com/ubuntu/20240301T030400Z";
      jammyIndex = "${jammy}/dists/jammy/main/binary-amd64/Packages.xz";
      jammyPackages = download jammyIndex "sha256-N8tX8VVMv6ccWinun/7hipqMF4K7BWjgh0t/9M6PnBE=";
      distdir = pkgs.linkFarm "bazel-distdir" ([
        javaArchive
        protoc36
        jammyPackages
        (jammyPackages // { name = "metadata-${builtins.hashString "sha256" jammyIndex}"; })
        (download "${jammy}/pool/main/c/ca-certificates/ca-certificates_20211016_all.deb"
          "sha256-Hrlo+3F2QNRmH3d6Ph/7TE/vlWvNJOEIT/Gn5e4vSgM=")
        (download "https://github.com/aspect-build/zstd-prebuilt/releases/download/v1.5.6-bcr1/zstd_linux_amd64"
          "sha256-DwvRGTUJpZhinX+nRcSwttX6ZxngyUwB7w8g5GbYAac=")
        (download "https://github.com/astral-sh/python-build-standalone/releases/download/20261026/cpython-3.14.10+20261026-x86_64-unknown-linux-gnu-install_only.tar.gz"
          "sha256-GzgCSSTrf0zwyrRde4cdHxmRNUGQ/M0mJax1KaQ3huI=")
        (download "https://github.com/astral-sh/python-build-standalone/releases/download/20261026/cpython-3.15.2+20261026-x86_64-unknown-linux-gnu-install_only.tar.gz"
          "sha256-CNSukCSnz707cOVZJBr6JXHNMgjXvV+W+I4AgN1Akqo=")
        (download "https://github.com/bazelbuild/rules_fuzzing/archive/v0.5.3.tar.gz"
          "sha256-CCdEIsQ4NBbfX5gpQ+QNWBQfdJwJAIu3gEQO7OaxE+Q=")
        (download "https://dl.google.com/go/go1.27.4.linux-amd64.tar.gz"
          "sha256-ciZzbCM5cZzaKPvzpU1xqmO87+N26YzvAANCaNqySEA=")
        (download "https://github.com/bazel-contrib/rules_img/releases/download/v0.3.28/img_linux_amd64"
          "sha256-8OK00v0dn9tZIpTqzwR/CDSnp3hDFKUwVnSdSAny0xc=")
        (download "https://github.com/google/google-java-format/releases/download/v1.17.0/google-java-format-1.17.0-all-deps.jar"
          "sha256-MwaLu9zhCZmC7BFx9eICiY6zXykZz0hhQeQ5/G46QgM=")
        # rules_lint brings in rules_buf, whose registration downloads
        # the entire host tool suite during Bazel 9 toolchain resolution.
        (download "https://github.com/bufbuild/buf/releases/download/v1.47.2/sha256.txt"
          "sha256-Gze3XcCnd6DLoX+iYEvJkG5Vu0xXiCPYt6j+P8n+RDk=")
        (download "https://github.com/bufbuild/buf/releases/download/v1.47.2/buf-Linux-x86_64"
          "sha256-OgxNqNRu6oE2r/pj2yAsdqRPgRI4QWC3PD//sc8Utdg=")
        (download "https://github.com/bufbuild/buf/releases/download/v1.47.2/protoc-gen-buf-breaking-Linux-x86_64"
          "sha256-4yaqgjapbyk5PDccBmWmqDKtEZtvlfkNeluuZth5wtw=")
        (download "https://github.com/bufbuild/buf/releases/download/v1.47.2/protoc-gen-buf-lint-Linux-x86_64"
          "sha256-ApUxx7LUCRNHrTFZ6gC+LLH9kds2g6/kE9DzV0rriPw=")
        (download "https://github.com/hermeticbuild/rules_rust/releases/download/source-00f8db0ed456a59c5bf0643692cc5b30e564018e/rules_rust-00f8db0ed456a59c5bf0643692cc5b30e564018e.tar.gz"
          "sha256-Z3RuLjo5ikuYo2rSkVNS2VxjyFDiwrGP1PODCpyqP2k=")
        (let url = "https://github.com/hermeticbuild/rust-redist/releases/download/1.97.1/manifest.json";
         in (download url "sha256-dNg8Hiv2Iaz0Bm7z3CTwOKQoS13KT8jI2xEWH3YEhg8=") // {
           name = "metadata-${builtins.hashString "sha256" url}";
         })
        (download "https://github.com/bazelbuild/buildtools/releases/download/v10.3.0/buildifier-linux-amd64"
          "sha256-VZPTIo9LHYGkPW+WctzNnAm7dgNS5cmQJQR18D9UHgo=")
        (download "https://github.com/mvdan/gofumpt/releases/download/v0.12.0/gofumpt_v0.12.0_linux_amd64"
          "sha256-O8T8rUl0OZGPX1bUmH3kcJqZ2go1XmvsE6cnhTKwHTg=")
        (download "https://github.com/astral-sh/ruff/releases/download/0.17.6/ruff-x86_64-unknown-linux-musl.tar.gz"
          "sha256-PI1aQmRVjfixWHzjJAm2WAabah71v+TSeUMesdtioYM=")
        (download "https://github.com/koalaman/shellcheck/releases/download/v0.11.0/shellcheck-v0.11.0.linux.x86_64.tar.xz"
          "sha256-jDvhKwXVwXegTCnjx4zomshvFZVoHKsUm2W5fE4icZg=")
        # rules_lint's Ruff aspect resolves the patcher's diffutils toolchain.
        (download "https://github.com/kormide/diffutils-prebuilt/releases/download/3.12/cmp_linux_amd64"
          "sha256-qXWMxGR3OP/eEy3xlLwp4qmc+LYrgMAa4mep6xfcMws=")
        (download "https://github.com/kormide/diffutils-prebuilt/releases/download/3.12/diff_linux_amd64"
          "sha256-q6OnxPKtPHwm/ibHbmsndi44J8wowq/yJtMsIDK1z6I=")
        (download "https://github.com/kormide/diffutils-prebuilt/releases/download/3.12/diff3_linux_amd64"
          "sha256-QM0oHc42n3mW0lX3PyHZGYMIIGGLxhw5nq5KovD8Dm0=")
        (download "https://github.com/kormide/diffutils-prebuilt/releases/download/3.12/sdiff_linux_amd64"
          "sha256-qo3DxtugZqmFj2vjIsq4DZf1K63objzl3o1cnTSaiPs=")
        (download "https://github.com/aspect-build/rules_lint/releases/download/v2.9.1/sarif_parser-linux_amd64"
          "sha256-LZch5nyvEFzXjKlZFzfWkyq8dl5e0NwnKrBqMZmOQdU=")
        (let url = "https://github.com/opentofu/opentofu/releases/download/v1.11.6/tofu_1.11.6_SHA256SUMS";
         in (download url "sha256-RS43luxN9JA4EwxOmH+in2HQU3N83DmUO0rFWmVY+9k=") // {
           name = "metadata-${builtins.hashString "sha256" url}";
         })
        (download "https://github.com/opentofu/opentofu/releases/download/v1.11.6/tofu_1.11.6_linux_amd64.zip"
          "sha256-aAJr43b4kQoxhkWsxl8h2os5q4aUbLDdbNFu8XBfNLM=")
        (download "https://github.com/bazel-contrib/bazel-lib/releases/download/v3.7.0/spawn_binary-linux_amd64"
          "sha256-//VjMd78HBkaYgY8gSy8YA+0LKWCTtpP1B5gGoBNNrQ=")
        (download "https://github.com/bazel-contrib/bazel-lib/releases/download/v3.7.0/copy_directory-linux_amd64"
          "sha256-qnFbhXTYIc6mqD+GbjMjmnp9KD2507sUG3+ZZtSo3Gc=")
        (download "https://github.com/mikefarah/yq/releases/download/v4.45.2/yq_linux_amd64"
          "sha256-FC9diPjpnIOjnMTChEF5TASwZn3U1Q5p//XjYwcA62k=")
        (download "https://github.com/hermeticbuild/bsdtar-prebuilt/releases/download/v3.8.1-3/tar_linux_amd64"
          "sha256-riTbw+z2rWKML90gWlI0f9REZYnnUEaXZmaeJcuA4is=")
        # Default Linux SDK selected by rules_nodejs 6.7.7.
        (download "https://nodejs.org/dist/v22.23.4/node-v22.23.4-linux-x64.tar.xz"
          "sha256-GAW8015oFVWb0uuX20ONP9sOs6XmqXe3wbrcp2M36c4=")
        # Newer than the release table shipped in rules_nodejs 6.7.7.
        (let url = "https://nodejs.org/dist/v26.13.1/SHASUMS256.txt";
         in (download url "sha256-QfTI/3wGNFWEadb2yHRM7PQX0/0K7VxXs8LFcTNaYtw=") // {
           name = "metadata-${builtins.hashString "sha256" url}";
         })
        (download "https://nodejs.org/dist/v26.13.1/node-v26.13.1-linux-x64.tar.xz"
          "sha256-XAY+Rrqw+8HBfMRF1/8SnL3NBHG+btg7arhk+BQ7yGQ=")
        # bazel_lib 3.7.0's default Linux toolchain and the benchmark edit.
        (download "https://github.com/uutils/coreutils/releases/download/0.5.0/coreutils-0.5.0-x86_64-unknown-linux-musl.tar.gz"
          "sha256-3Dztb6jqY/IGQLTLYQAXxK+o/a9jGMmYFhu69ee/yDA=")
        (download "https://github.com/uutils/coreutils/releases/download/0.1.0/coreutils-0.1.0-x86_64-unknown-linux-musl.tar.gz"
          "sha256-RjZINHsfwzdBSoZL2pYMnL0b1KVA80TAEP9bs1GZ5tc=")
        (download "https://github.com/uutils/coreutils/releases/download/0.0.28/coreutils-0.0.28-x86_64-unknown-linux-musl.tar.gz"
          "sha256-TTUsIpXa8imHQfzQVlzU4H1T3ltjUpcvJHMYHvid7Gw=")
        (download "${launcherRelease}/runfiles-stub-x86_64-linux" "sha256-0/MHKfB0fv+HOHTNCKERz6GSfPWtx4Yrroku+gRQ12o=")
        (download "${launcherRelease}/finalize-stub-x86_64-linux" "sha256-x6CcZg+ZgVAwWzK9xhmCDsHHtKi+FTkByx4yw7oOROk=")
        # Registered by aspect_bazel_lib even for builds that only use Node.
        (download "https://github.com/bats-core/bats-core/archive/v1.10.0.tar.gz"
          "sha256-oan3h1qktqlIDKOE1YZfHM8bCx+urWtHqkfXlwmlxf0=")
        (archive "bazel-skylib" "1.6.1" "sha256-nziIakBUjG6WwQa3UvJCEw7hGqoGila6flb0UR8z5PI=")
        (archive "rules_cc" "0.0.9" "sha256-IDeHW5pEVtzkp50RKorohbvEqtlo5lh9ym5k86CQDN8=")
        (archive "rules_python" "0.24.0" "sha256-CoADsEQpTXhArH2dc+7wXWzraC11FngaTsYu6zRwJXg=")
        (download "https://raw.githubusercontent.com/datasets/world-cities/048e93f02a0d34f788e91e1bf2f2f59c7a4c9687/data/world-cities.csv"
          "sha256-TSRpcpvmG1X8x1irFr9ZAZZzP/mfHIDjYWI97LNKw10=")
        (download "https://raw.githubusercontent.com/datasets/emojis/4b470b8f873e47e7443b38ab1a1d8875d6f7253f/data/emojis.csv"
          "sha256-l2jtIS0jZodJx0xqZNBo7YGP2h7LeqZWFlXVgZLbY4I=")
      ] ++ npm.archives ++ map scopedArchive scopedModules ++ map moduleArchive bazel9Modules ++ map moduleArchive [
        "platforms/0.0.9" "rules_python/0.22.1" "rules_java/7.6.5"
        "apple_support/1.5.0" "bazel_features/1.11.0" "rules_license/0.0.7"
        "abseil-cpp/20230802.0" "googletest/1.14.0" "rules_python/0.25.0"
        "rules_foreign_cc/0.9.0" "google_benchmark/1.8.2"
        "bazel_skylib/1.7.1" "platforms/0.0.10" "glog/0.5.0" "gflags/2.2.2"
        "platforms/0.0.11" "sqlite3/3.49.1" "rules_cc/0.0.14"
        "rules_java/7.11.1" "rules_proto/5.3.0-21.7" "abseil-cpp/20230802.1"
        "abseil-cpp/20240722.0" "zlib/1.3.1.bcr.3" "rules_python/0.33.2"
        "rules_proto/6.0.0-rc1" "apple_support/1.15.1"
        "aspect_rules_js/2.2.0" "aspect_bazel_lib/2.8.1" "rules_nodejs/6.3.0"
      ]);
      bazelTools = pkgs.runCommand "fazel-bazel-tools" {} ''
        mkdir -p "$out/tools"
        cp ${bazelSrc}/src/MODULE.tools "$out/MODULE.bazel"
        cp -R ${bazelSrc}/tools/{sh,python,windows} "$out/tools/"
        mkdir -p "$out/tools/test"
        cp ${bazelSrc}/tools/test/BUILD.tools "$out/tools/test/BUILD"
        cp ${bazelSrc}/tools/test/{*.sh,extensions.bzl} "$out/tools/test/"
        mkdir -p "$out/tools/build_defs/repo"
        cp -R ${bazelSrc}/tools/build_defs/cc "$out/tools/build_defs/"
        cp ${bazelSrc}/tools/build_defs/repo/{BUILD,utils.bzl,git_worker.bzl,cache.bzl} "$out/tools/build_defs/repo/"
        mkdir -p "$out/tools/bash/runfiles"
        cp ${bazelSrc}/tools/bash/runfiles/BUILD.tools "$out/tools/bash/runfiles/BUILD"
        cp ${bazelSrc}/tools/bash/runfiles/runfiles.bash "$out/tools/bash/runfiles/"
        mkdir -p "$out/tools/jdk"
        sed '1c#!${scriptBash}/bin/bash' \
          ${bazelSrc}/src/main/java/com/google/devtools/build/lib/bazel/rules/java/java_stub_template.txt \
          > "$out/tools/jdk/java_stub_template.txt"
        mkdir -p "$out/tools/cpp"
        cp ${bazelSrc}/tools/cpp/BUILD.tools "$out/tools/cpp/BUILD"
        cp ${bazelSrc}/tools/cpp/{toolchain_utils.bzl,cc_toolchain_config_lib.bzl,lib_cc_configure.bzl} "$out/tools/cpp/"
        # Match //tools/cpp/runfiles:srcs_for_embedded_tools in Bazel 7.
        mkdir -p "$out/tools/cpp/runfiles"
        cp ${bazelSrc}/tools/cpp/runfiles/BUILD.tools "$out/tools/cpp/runfiles/BUILD"
        cp ${bazelSrc}/tools/cpp/runfiles/runfiles_src.h "$out/tools/cpp/runfiles/runfiles.h"
        sed 's|^#include.*/runfiles_src.h.*|#include "tools/cpp/runfiles/runfiles.h"|' \
          ${bazelSrc}/tools/cpp/runfiles/runfiles_src.cc > "$out/tools/cpp/runfiles/runfiles.cc"
        mkdir -p "$out/src/conditions"
        cp ${bazelSrc}/src/conditions/BUILD.tools "$out/src/conditions/BUILD"
        # rules_python's executable rules reference the embedded launcher
        # and zipper even when neither is used to build the Linux script.
        export HOME="$TMPDIR"
        mkdir workspace
        cd workspace
        touch WORKSPACE
        install=$(${pkgs.bazel}/bin/bazel --batch --nohome_rc \
          --output_user_root="$TMPDIR/root" info install_base)
        cd "$install/embedded_tools"
        cp -R --parents tools/launcher src/tools/launcher tools/zip "$out/"
      '';
      # Use the same embedded repository on both sides. Bazel's test
      # runner and XML generator need a Bash shebang in the Nix sandbox.
      bazel9Tools = pkgs.runCommand "fazel-bazel9-tools" {} ''
        export HOME="$TMPDIR"
        mkdir workspace
        cd workspace
        touch MODULE.bazel
        install=$(${pkgs.bazel_9}/bin/bazel --batch --nohome_rc \
          --output_user_root="$TMPDIR/root" info install_base)
        cp -R "$install/embedded_tools" "$out"
        sed -i '1c#!${pkgs.bash}/bin/bash' "$out"/tools/test/{test-setup,generate-xml}.sh
      '';
      # Isolate packages whose parent workspaces register unrelated SDKs.
      # Copy the upstream BUILD files, macros and sources without edits.
      packageTree = name: src: paths: pkgs.runCommand name {} ''
        mkdir "$out"
        cd ${src}
        cp -R --parents ${pkgs.lib.escapeShellArgs paths} "$out/"
        grep '^workspace(name = "[^"]*")$' WORKSPACE > "$out/WORKSPACE" || touch "$out/WORKSPACE"
      '';
      # actions.run with use_default_shell_env=False has no action PATH.
      examplesShell = pkgs.writeShellScript "examples-bash" ''
        export PATH=${toolPath}
        exec ${pkgs.bash}/bin/bash "$@"
      '';
      proto = import ./integration/proto.nix { inherit pkgs ortools protoc36; };
      # Gazelle's fetch_repo invokes the selected Go SDK. Give both build
      # tools an offline module proxy with the original upstream bytes.
      uuidProxy = pkgs.linkFarm "go-module-proxy" (pkgs.lib.mapAttrsToList (ext: hash:
        let name = "github.com/google/uuid/@v/v1.6.0.${ext}";
        in { inherit name; path = pkgs.fetchurl { url = "https://proxy.golang.org/${name}"; inherit hash; }; }
      ) {
        info = "sha256-2Hu7xHU9VtxRvlU/k5Qh0tpc39PHM8iIzduvrvVtcGA=";
        mod = "sha256-c9pHtjOLAKCC/UUao1oyc9OtwJuOm7qY2rAQkeQCr24=";
        zip = "sha256-0PAvN3IX9CcC4lloTgZEHtv1FA3dzDS6m+pWA4s4pu0=";
      });
      # Pin the complete file proxy as one tree. Gazelle also needs buildtools
      # when it encounters grpc-gateway's checked-in Bazel packages.
      otelProxy = pkgs.runCommand "otel-1.48.0-go-proxy" {
        nativeBuildInputs = [ pkgs.go pkgs.cacert ];
        outputHashMode = "recursive";
        outputHash = "sha256-PqhJ/2+hvhek+jNw8m9C1TW6f+k7cOhbCLyziaOhmlM=";
      } ''
        export HOME="$TMPDIR" GOPATH="$TMPDIR/go" GOPROXY=https://proxy.golang.org GOSUMDB=off
        go mod download github.com/bazelbuild/buildtools@v0.0.0-20250930140053-2eb4fccefb52 \
          $(awk '$2 !~ /\/go.mod$/ {print $1 "@" $2}' ${./integration/otel.sum})
        cd "$GOPATH/pkg/mod/cache/download"
        mkdir "$out"
        find . \( -name '*.zip' -o -name '*.mod' -o -name '*.info' \) -exec cp --parents -t "$out" {} +
      '';
      env = {
        CGO_ENABLED = "0";
        GO_MODULE_PROXY = "file://${uuidProxy}";
        OTEL_MODULE_PROXY = "file://${otelProxy}";
        BAZEL_SH = "${pkgs.bash}/bin/bash";
        BAZEL_DISTDIR = "${distdir}";
        BAZEL_REGISTRY = "${registry}";
        BAZEL_9 = "${pkgs.bazel_9}/bin/bazel";
        BAZEL_9_PATCHES = builtins.concatStringsSep ":" (
          map (m: "${distdir}/modules/${m}") scopedModules ++
          map (m: "${registry}/modules/${m}/patches")
            (builtins.filter (m: builtins.pathExists "${registry}/modules/${m}/patches") bazel9Modules));
        FAZEL_BAZEL_TOOLS = "${bazelTools}";
        FAZEL_BAZEL_TOOLS_9 = "${bazel9Tools}";
        FAZEL_PYTHON = "${pkgs.python3}/bin/python3";
        FAZEL_JAVA_HOME = pkgs.jdk21_headless.home;
        FAZEL_JAVA_TOOLS = "${javaTools}/java_tools";
        FAZEL_PROTOBUF = proto.toolchain;
        FAZEL_PROTOBUF_27 = proto.glopToolchain;
        MODULE_ORTOOLS_SRC = proto.workspace;
        ORTOOLS_DESCRIPTORS_SRC = proto.descriptors;
        ORTOOLS_PYTHON_SRC = proto.python;
        MODULE_GLOP_SRC = proto.glop;
        MODULE_CPSAT_SRC = proto.cpsat;
        MODULE_JS_SRC = import ./integration/js.nix { inherit pkgs; };
        MODULE_VITEST_SRC = import ./integration/js.nix { inherit pkgs; vitest = true; };
        MODULE_VITEST_SDK_SRC = vitestSDK;
        MODULE_NPM_SRC = npm.src;
        MODULE_PNPM_SRC = npm.pnpmSrc;
        MODULE_LINKS_SRC = npm.linksSrc;
        MODULE_NODE_MODULES_SRC = npm.linkedSrc;
        MODULE_DATA_SRC = "${examples}/bzlmod/03-introduce_dependencies_with_module_extension";
        MODULE_SHELL_SRC = "${examples}/bzlmod/04-local_config_and_register_toolchains";
        FAZEL_TOOL_PATH = toolPath;
        FAZEL_SCRIPT_SHELL = "${scriptBash}/bin/bash";
        RE2_SRC = "${re2}";
        MODULE_RE2_SRC = "${re2Modules}";
        MODULE_GENERATORS_SRC = "${generators}/rules";
        MODULE_TRANSITIONS_SRC = "${generators}/configurations";
        MODULE_JAVA_SRC = "${generators}/java-tutorial";
        MODULE_STARLARK_SRC = import ./integration/starlark.nix { inherit pkgs bazelSrc; };
        MODULE_LOGGING_SRC = "${generators}/bzlmod/01-depend_on_bazel_module";
        # Run the three targets in SQLite's upstream BCR presubmit as a consumer.
        MODULE_SQLITE_SRC = pkgs.writeTextDir "MODULE.bazel" ''
          bazel_dep(name = "sqlite3", version = "3.49.1")
        '';
        MODULE_BOOKS_SRC = "${generators}/bzlmod/05-integrate_third_party_package_manager";
        MODULE_DEV_SRC = "${generators}/bzlmod/06-specify_dev_dependency";
        VARIABLES_SRC = "${generators}/make-variables";
        MODULE_FILTERS_SRC = pkgs.runCommand "bazel-shell-generators" {} ''
          cp -R ${generators}/rules "$out"
          chmod -R u+w "$out"
          for script in "$out"/computed_dependencies/{comments,spaces}.sh "$out"/actions_run/merge.sh; do
            sed -i '1c#!${examplesShell}' "$script"
          done
        '';
        BROTLI_SRC = "${brotli}";
        DOUBLE_CONVERSION_SRC = "${doubleConversion}";
        # Keep Google's BUILD and all tests intact. Supply only the Bzlmod
        # dependencies needed to run the modern Starlark C++ rules.
        DOUBLE_CONVERSION_9_SRC = pkgs.runCommand "double-conversion-rules-cc-9" {} ''
          mkdir "$out"
          cp -R ${doubleConversion}/. "$out/"
          cp ${./integration/cc9/MODULE.bazel} "$out/MODULE.bazel"
        '';
        # Keep the BCR overlay and source patch. The library needs the split
        # rules_cc entry points, but not the executable's m4 runtime.
        FLEX_SRC = pkgs.runCommand "flex-library-2.6.4" {} ''
          mkdir "$out"
          cd "$out"
          tar -xzf ${(moduleArchive "flex/2.6.4").path} --strip-components=1
          patch -p1 < ${registry}/modules/flex/2.6.4/patches/hardcode_int_max_log10.patch
          cp ${registry}/modules/flex/2.6.4/overlay/BUILD.bazel .
          cat > WORKSPACE <<'EOF'
          workspace(name = "flex")
          load("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")
          ${workspaceArchive "rules_cc" "0.0.14"}
          EOF
        '';
        # The released rules and examples share one archive. Keep the
        # example packages intact and load the rule set as @rules_cc.
        CC_API_SRC = pkgs.runCommand "rules-cc-examples-0.0.14" {} ''
          mkdir "$out"
          cd "$out"
          tar -xzf ${(moduleArchive "rules_cc/0.0.14").path} --strip-components=1 \
            rules_cc-0.0.14/examples/{my_c_archive,my_c_compile,write_cc_toolchain_cpu}
          cat > WORKSPACE <<'EOF'
          workspace(name = "demo")
          load("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")
          ${workspaceArchive "rules_cc" "0.0.14"}
          ${workspaceArchive "bazel_skylib" "1.6.1"}
          EOF
        '';
        CC_API_9_SRC = pkgs.runCommand "rules-cc-examples-0.2.30" {} ''
          mkdir "$out"
          cd "$out"
          tar -xzf ${(moduleArchive "rules_cc/0.2.30").path} --strip-components=1 \
            rules_cc-0.2.30/examples/{my_c_archive,my_c_compile} \
            rules_cc-0.2.30/cc/{action_names.bzl,private/rules_impl/function_providing_rule.bzl} \
            rules_cc-0.2.30/cc/toolchains/{actions,actions.bzl,cc_toolchain_info.bzl,impl/collect.bzl}
          # Keep the action provider consumer inside its upstream load visibility.
          touch cc/BUILD cc/toolchains/BUILD cc/toolchains/impl/BUILD
          cp -R ${./integration/cc9}/. .
        '';
        VENV_SRC = pkgs.runCommand "rules-venv-mypy-0.40.0" {} ''
          mkdir "$out"
          cd "$out"
          tar -xzf ${(moduleArchive "rules_venv/0.40.0").path} ./python
          cp -R ${./integration/venv}/. .
        '';
        VENV_RUFF_SRC = pkgs.runCommand "rules-venv-ruff-0.40.0" {} ''
          mkdir -p "$out/tools"
          cd "$out"
          cp -R ${env.VENV_SRC}/. .
          chmod -R u+w .
          cp ${./integration/venv_ruff}/{BUILD,tools.bzl} .
          cat ${./integration/venv_ruff/MODULE.extra} >> MODULE.bazel
          # Keep the upstream venv wrapper and runfiles implementation.
          # Bind them to Nix Python instead of fetching a second interpreter.
          tar -xzf ${(moduleArchive "rules_python/2.5.2").path} --strip-components=1 \
            rules_python-2.5.2/python/runfiles/{__init__.py,runfiles.py,py.typed}
          cp ${./integration/venv_ruff/runfiles.BUILD} python/runfiles/BUILD.bazel
          cp python/venv/private/venv_process_wrapper.py tools/
          sed '1s|/bin/sh|${pkgs.bash}/bin/bash|' python/venv/private/entrypoint.sh > tools/entrypoint.sh
          cp ${pkgs.writeShellScript "python" ''exec ${pkgs.python3}/bin/python3 "$@"''} tools/python.sh
        '';
        FLATBUFFERS_SRC = packageTree "flatbuffers-generator" flatbuffers [ "BUILD" "build_defs.bzl" "include" "src" "tests" "grpc" ];
        SKYLIB_SRC = packageTree "skylib-rules" skylib [ "lib" "rules" "tests" ];
        BAZEL_SRC = packageTree "bazel-runfiles" bazelSrc [ "tools/cpp/runfiles" ];
        RULES_NODE_SRC = packageTree "node-runfiles" rulesNode [ "packages/runfiles/test" ];
        EXAMPLES_SRC = packageTree "bazel-rule-examples" "${examples}/rules" [ "actions_write" "implicit_output" "predeclared_outputs" "shell_command" ];
        # run_shell defaults to use_default_shell_env=False, bypassing --action_env.
        EXAMPLES_SHELL = examplesShell;
      };
      fazel = pkgs.buildGoModule {
        pname = "fazel";
        version = "0.1.0";
        src = ./.;
        vendorHash = "sha256-Qe9+2zXiJwq+gksr0OINCBZJ/nXygv7nsPFdMQrJAPU=";
        inherit env;
        subPackages = [ "cmd/fazel" ];
        nativeBuildInputs = [ pkgs.makeWrapper ];
        nativeCheckInputs = testTools;
        checkPhase = ''
          runHook preCheck
          export HOME="$TMPDIR"
          # The build sandbox lacks /usr/bin/env. Pin the interpreter for
          # both tools without changing the Python body or Starlark rules.
          if [ ! -x /usr/bin/env ]; then
            export LIBRARIAN_SRC="$TMPDIR/librarian"
            cp -R ${generators}/bzlmod/utils/librarian "$LIBRARIAN_SRC"
            chmod -R u+w "$LIBRARIAN_SRC"
            patchShebangs "$LIBRARIAN_SRC/librarian.py"
          fi
          # This deadline covers every upstream Bazel and Fazel invocation
          # in the integration package, including both OR-Tools solvers.
          go test -timeout=60m -count=1 -v ./...
          runHook postCheck
        '';
        postInstall = ''
          wrapProgram "$out/bin/fazel" --set FAZEL_TOOL_PATH "${toolPath}" \
            --prefix PATH : "${pkgs.lib.makeBinPath [ pkgs.patch pkgs.gitMinimal pkgs.bash pkgs.xz pkgs.zstd strictIgzip pkgs.getent ]}" \
            --set FAZEL_SCRIPT_SHELL "${env.FAZEL_SCRIPT_SHELL}" \
            --set FAZEL_PYTHON "${env.FAZEL_PYTHON}" \
            --set FAZEL_JAVA_HOME "${env.FAZEL_JAVA_HOME}" \
            --set FAZEL_JAVA_TOOLS "${env.FAZEL_JAVA_TOOLS}" \
            --set FAZEL_PROTOBUF "${env.FAZEL_PROTOBUF}" \
            --set FAZEL_PROTOBUF_27 "${env.FAZEL_PROTOBUF_27}" \
            --set FAZEL_BAZEL_TOOLS "${bazelTools}" \
            --set FAZEL_BAZEL_TOOLS_9 "${bazel9Tools}"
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

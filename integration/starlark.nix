{ pkgs, bazelSrc }:
let
  # Use the versions and checksums from Bazel's own rules_jvm_external lock.
  artifacts = (builtins.fromJSON (builtins.readFile "${bazelSrc}/maven_install.json")).artifacts;
  jar = coordinate:
    let
      inherit (artifacts.${coordinate}) version shasums;
      parts = pkgs.lib.splitString ":" coordinate;
      group = builtins.replaceStrings [ "." ] [ "/" ] (builtins.head parts);
      name = builtins.elemAt parts 1;
      file = pkgs.fetchurl {
        url = "https://repo.maven.apache.org/maven2/${group}/${name}/${version}/${name}-${version}.jar";
        sha256 = shasums.jar;
      };
    in "cp ${file} third_party/${name}.jar";
in pkgs.runCommand "bazel-starlark-java-7.6.0" {} ''
  mkdir -p "$out"/{third_party,src}
  cd ${bazelSrc}
  cp -R --parents src/{main,test}/java/net/starlark/java src/conditions "$out/"
  cd "$out"
  cp ${bazelSrc}/LICENSE .
  echo 'filegroup(name = "license", srcs = ["LICENSE"], visibility = ["//visibility:public"])' > BUILD
  cat > MODULE.bazel <<'EOF'
  bazel_dep(name = "rules_java", version = "7.11.1")
  bazel_dep(name = "bazel_skylib", version = "1.6.1")
  bazel_dep(name = "platforms", version = "0.0.9")
  EOF
  cp ${./starlark-third-party.BUILD} third_party/BUILD
  ${pkgs.lib.concatMapStringsSep "\n" jar [
    "com.google.auto.value:auto-value" "com.google.auto.value:auto-value-annotations"
    "com.google.testing.compile:compile-testing" "com.google.auto:auto-common"
    "com.google.guava:guava" "com.google.guava:guava-testlib" "com.google.guava:failureaccess"
    "com.google.code.findbugs:jsr305" "com.google.errorprone:error_prone_annotations"
    "com.google.j2objc:j2objc-annotations" "org.checkerframework:checker-qual"
    "com.google.flogger:flogger" "com.google.flogger:flogger-system-backend"
    "com.google.flogger:google-extensions" "com.google.truth:truth"
    "com.google.truth.extensions:truth-java8-extension"
    "junit:junit" "org.hamcrest:hamcrest-core" "org.ow2.asm:asm"
  ]}
''

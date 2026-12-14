{ pkgs, ortools }:
let
  protobuf = pkgs.protobuf_21;
  # Bind Bazel's default @com_google_protobuf labels to one Nix build of
  # protoc, its matching schemas, headers and C++ runtime.
  toolchain = pkgs.runCommand "fazel-protobuf-${protobuf.version}" {} ''
    mkdir "$out"
    cd "$out"
    cp ${protobuf}/bin/protoc .
    cp -R ${protobuf.dev}/include .
    cp -R ${protobuf.proto}/include/google .
    echo 'module(name = "protobuf", version = "21.12")' > MODULE.bazel
    cat > BUILD <<'EOF'
    package(default_visibility = ["//visibility:public"])
    exports_files(["protoc"])
    cc_library(
        name = "protobuf",
        hdrs = glob(["include/**/*.h", "include/**/*.inc"]),
        includes = ["include"],
        linkopts = ["-L${protobuf.lib}/lib", "-lprotobuf"],
    )
    TYPES = ["any", "duration", "empty", "timestamp", "wrappers", "descriptor", "field_mask", "struct"]
    [proto_library(name = name + "_proto", srcs = ["google/protobuf/" + name + ".proto"]) for name in TYPES]
    proto_lang_toolchain(
        name = "cc_toolchain",
        command_line = "--cpp_out=$(OUT)",
        runtime = ":protobuf",
        blacklisted_protos = [":" + name + "_proto" for name in TYPES],
    )
    EOF
  '';
in {
  inherit toolchain;
  workspace = pkgs.runCommand "ortools-protos-9.11" {} ''
    mkdir "$out"
    cd ${ortools}
    find ortools -name '*.proto' -o -name BUILD.bazel | tar -cT - | tar -xC "$out"
    cd "$out"
    cat > MODULE.bazel <<'EOF'
    module(name = "ortools")
    bazel_dep(name = "rules_proto", version = "5.3.0-21.7")
    bazel_dep(name = "rules_cc", version = "0.0.9")
    bazel_dep(name = "rules_python", version = "0.22.1")
    bazel_dep(name = "rules_java", version = "7.6.5")
    bazel_dep(name = "bazel_skylib", version = "1.6.1")
    bazel_dep(name = "protobuf", version = "21.12", repo_name = "com_google_protobuf")
    local_path_override(module_name = "protobuf", path = "${toolchain}")
    EOF
    cat > BUILD <<'EOF'
    cc_binary(name = "roundtrip", srcs = ["roundtrip.cc"], deps = ["//ortools/math_opt:rpc_cc_proto"])
    EOF
    cat > roundtrip.cc <<'EOF'
    #include "ortools/math_opt/rpc.pb.h"
    int main() {
      operations_research::math_opt::SolveRequest request, decoded;
      request.mutable_model()->set_name("roundtrip");
      return !decoded.ParseFromString(request.SerializeAsString()) ||
             decoded.model().name() != "roundtrip";
    }
    EOF
  '';
}

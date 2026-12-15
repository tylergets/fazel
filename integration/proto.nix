{ pkgs, ortools, protoc36 }:
let
  # Bind Bazel's default @com_google_protobuf labels to one Nix build of
  # protoc, its matching schemas, headers and C++ runtime.
  mkToolchain = protobuf: withAbsl: pkgs.runCommand "fazel-protobuf-${protobuf.version}" {} ''
    mkdir "$out"
    cd "$out"
    cp ${protobuf}/bin/protoc .
    cp -R ${protobuf.dev}/include .
    cp -R ${protobuf.proto}/include/google .
    echo 'module(name = "protobuf", version = "${protobuf.version}")' > MODULE.bazel
    ${pkgs.lib.optionalString withAbsl ''
      echo 'bazel_dep(name = "abseil-cpp", version = "20240722.0")' >> MODULE.bazel
    ''}
    cat > BUILD <<'EOF'
    package(default_visibility = ["//visibility:public"])
    exports_files(["protoc"])
    cc_library(
        name = "protobuf",
        hdrs = glob(["include/**/*.h", "include/**/*.inc"]),
        includes = ["include"],
        ${pkgs.lib.optionalString withAbsl ''
        deps = [
            "@abseil-cpp//absl/container:btree",
            "@abseil-cpp//absl/container:flat_hash_map",
            "@abseil-cpp//absl/container:flat_hash_set",
            "@abseil-cpp//absl/log:absl_check",
            "@abseil-cpp//absl/log:absl_log",
            "@abseil-cpp//absl/status:statusor",
            "@abseil-cpp//absl/strings:cord",
            "@abseil-cpp//absl/synchronization",
            "@abseil-cpp//absl/utility:if_constexpr",
        ],
        ''}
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
  pythonRuntime = pkgs.fetchurl {
    url = "https://files.pythonhosted.org/packages/e4/04/d52c7016b04b6c5108f26691f9d33ec82a9b65d041f1a9c771137693d618/protobuf-7.36.2-py3-none-any.whl";
    hash = "sha256-vbOjRdSNuVjmzh8Y5Qi+sMyYHWTyQIhCdUnIZs0Dnx4=";
  };
  # OR-Tools 9.11 uses older native proto rules. Derive the Bazel 9
  # declarations from the imports, including the service without a target.
  # Both builders load the actual compiler toolchain from Protobuf's module.
  schemas = python: pkgs.runCommand "ortools-${if python then "python" else "descriptors"}-9.11" {} ''
    mkdir "$out"
    cd ${ortools}
    find ortools -name '*.proto' | tar -cT - | tar -xC "$out"
    cd "$out"
    cat ${./cc9/MODULE.bazel} > MODULE.bazel
    mkdir -p google/protobuf
    ${pkgs.unzip}/bin/unzip -qj ${protoc36.path} include/google/protobuf/{duration,wrappers}.proto -d google/protobuf
    ${pkgs.lib.optionalString python ''
      # Supply the matching pure Python runtime without compiling a second
      # protoc and Abseil or downloading a host Python toolchain.
      ${pkgs.unzip}/bin/unzip -q ${pythonRuntime} 'google/protobuf/*.py' -d runtime
      echo 'register_toolchains("//:lang_toolchain", "@rules_python//python/runtime_env_toolchains:all")' >> MODULE.bazel
      cp ${./pyproto/roundtrip.bzl} roundtrip.bzl
      cp ${./pyproto/roundtrip.py} roundtrip.py
      cp ${./pyproto/consumer.py} consumer.py
      cp ${./pyproto/consumer_test.py} consumer_test.py
      cp ${pkgs.writeShellScript "python3" ''exec ${pkgs.python3}/bin/python3 "$@"''} python3
      substitute ${./pyproto/BUILD} BUILD --replace-fail '@python@' '${pkgs.python3}/bin/python3'
    ''}
    ${pkgs.python3}/bin/python3 - <<'PY' >> BUILD
    import re
    from pathlib import Path

    def label(src):
        return src.replace("/", "_").removesuffix(".proto") + "_proto"

    python = ${if python then "True" else "False"}
    if not python:
        print('load("@protobuf//bazel:proto_library.bzl", "proto_library")')
        print('load("@protobuf//bazel:proto_descriptor_set.bzl", "proto_descriptor_set")')
    roots = []
    for path in sorted(Path(".").rglob("*.proto")):
        src = str(path)
        deps = [label(dep) for dep in re.findall(r'^import "([^"]+)";', path.read_text(), re.M)]
        if python and src == "ortools/math_opt/model.proto":
            # Route MathOpt through a source-less library and a virtual import.
            Path("schema").mkdir()
            path.rename("schema/model.proto")
            print(f'proto_library(name="model", srcs=["schema/model.proto"], deps={deps!r}, strip_import_prefix="schema", import_prefix="ortools/math_opt")')
            print(f'proto_library(name={label(src)!r}, deps=[":model"])')
        else:
            print(f'proto_library(name={label(src)!r}, srcs=[{src!r}], deps={deps!r})')
        if src.startswith("ortools/"):
            roots.append(label(src))
    rule = "py_proto_library" if python else "proto_descriptor_set"
    print(f'{rule}(name="ortools", deps={roots!r})')
    PY
  '';
in rec {
  toolchain = mkToolchain pkgs.protobuf_21 false;
  descriptors = schemas false;
  python = schemas true;
  # OR-Tools' text-format error collector uses the newer RecordError API.
  glopToolchain = mkToolchain pkgs.protobuf_27 true;
  glop = pkgs.runCommand "ortools-glop-9.11" {} ''
    mkdir "$out"
    cd ${ortools}
    mkdir "$out/ortools"
    cp -R ortools/{algorithms,base,glop,graph,linear_solver,lp_data,port,util} "$out/ortools/"
    cat > "$out/MODULE.bazel" <<'EOF'
    module(name = "ortools")
    bazel_dep(name = "rules_proto", version = "6.0.0-rc1")
    bazel_dep(name = "rules_cc", version = "0.0.9")
    bazel_dep(name = "rules_python", version = "0.33.2")
    bazel_dep(name = "rules_java", version = "7.6.5")
    bazel_dep(name = "bazel_skylib", version = "1.6.1")
    bazel_dep(name = "protobuf", version = "${pkgs.protobuf_27.version}", repo_name = "com_google_protobuf")
    local_path_override(module_name = "protobuf", path = "${glopToolchain}")
    bazel_dep(name = "abseil-cpp", version = "20240722.0", repo_name = "com_google_absl")
    bazel_dep(name = "zlib", version = "1.3.1.bcr.3")
    EOF
  '';
  cpsat = pkgs.runCommand "ortools-cpsat-9.11" {} ''
    cp -R ${glop} "$out"
    chmod u+w "$out/ortools"
    cp -R ${ortools}/ortools/sat "$out/ortools/"
  '';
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

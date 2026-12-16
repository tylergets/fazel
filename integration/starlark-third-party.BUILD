load("@rules_java//java:defs.bzl", "java_import", "java_library", "java_plugin")

package(default_visibility = ["//visibility:public"])

java_import(name = "jsr305", jars = ["jsr305.jar"])
java_import(name = "error_prone_annotations", jars = ["error_prone_annotations.jar"])
java_import(name = "guava-testlib", jars = ["guava-testlib.jar"])
java_import(
    name = "guava",
    jars = ["guava.jar", "failureaccess.jar", "checker-qual.jar", "j2objc-annotations.jar"],
    exports = [":error_prone_annotations", ":jsr305"],
)
java_import(name = "flogger", jars = ["flogger.jar", "flogger-system-backend.jar", "google-extensions.jar"])
java_import(name = "junit4", jars = ["junit.jar", "hamcrest-core.jar"])
java_import(name = "truth", jars = ["truth.jar", "truth-java8-extension.jar", "asm.jar"])
java_import(name = "auto_value_api", jars = ["auto-value-annotations.jar"])
java_import(name = "auto_value_lib", jars = ["auto-value.jar"])
java_import(name = "compile_testing", jars = ["compile-testing.jar", "auto-common.jar"])

java_plugin(
    name = "auto_value_plugin",
    processor_class = "com.google.auto.value.processor.AutoValueProcessor",
    deps = [":auto_value_lib"],
)

java_library(
    name = "auto_value",
    exported_plugins = [":auto_value_plugin"],
    exports = [":auto_value_api"],
)

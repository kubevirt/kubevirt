load("@rules_cc//cc:defs.bzl", "cc_toolchain", "cc_toolchain_suite")
load(":cc_toolchain_config.bzl", "cc_toolchain_config")
load(":cc_toolchain_config_cs10.bzl", "cc_toolchain_config_cs10")

package(default_visibility = ["//visibility:public"])

filegroup(name = "empty")

# CentOS Stream 9 toolchain (GCC 11)
cc_toolchain_config(name = "ppc64le_toolchain_config")

cc_toolchain(
    name = "ppc64le_toolchain",
    all_files = ":empty",
    compiler_files = ":empty",
    dwp_files = ":empty",
    linker_files = ":empty",
    objcopy_files = ":empty",
    strip_files = ":empty",
    toolchain_config = ":ppc64le_toolchain_config",
    toolchain_identifier = "ppc64le-toolchain",
)

# CentOS Stream 10 toolchain (GCC 14)
cc_toolchain_config_cs10(name = "ppc64le_toolchain_config_cs10")

cc_toolchain(
    name = "ppc64le_toolchain_cs10",
    all_files = ":empty",
    compiler_files = ":empty",
    dwp_files = ":empty",
    linker_files = ":empty",
    objcopy_files = ":empty",
    strip_files = ":empty",
    toolchain_config = ":ppc64le_toolchain_config_cs10",
    toolchain_identifier = "ppc64le-toolchain-cs10",
)

cc_toolchain_suite(
    name = "gcc_toolchain",
    tags = ["manual"],
    toolchains = {
        "ppc64le": ":ppc64le_toolchain",
    },
)

# CS9 toolchain - for cross-compilation from x86_64
toolchain(
    name = "ppc64le_linux_toolchain",
    exec_compatible_with = [
        "@platforms//os:linux",
        "@platforms//cpu:x86_64",
    ],
    target_compatible_with = [
        "@platforms//os:linux",
        "@platforms//cpu:ppc64le",
    ],
    toolchain = ":ppc64le_toolchain",
    toolchain_type = "@rules_cc//cc:toolchain_type",
)

# CS10 toolchain - selected when centos_stream_version=10
toolchain(
    name = "ppc64le_linux_toolchain_cs10",
    exec_compatible_with = [
        "@platforms//os:linux",
        "@platforms//cpu:x86_64",
    ],
    target_compatible_with = [
        "@platforms//os:linux",
        "@platforms//cpu:ppc64le",
    ],
    target_settings = [
        "//rpm:is_cs10",
    ],
    toolchain = ":ppc64le_toolchain_cs10",
    toolchain_type = "@rules_cc//cc:toolchain_type",
)

load("//tools:defs.bzl", "go_library", "go_test")
load("//tools/go_generics:defs.bzl", "go_template_instance")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_template_instance(
    name = "test_refs",
    out = "test_refs.go",
    package = "tests",
    prefix = "test",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "refCountedStruct",
    },
)

go_library(
    name = "tests",
    srcs = [
        "array.go",
        "bench.go",
        "graph.go",
        "integer.go",
        "load.go",
        "map.go",
        "register.go",
        "struct.go",
        "test_refs.go",
        "tests.go",
        "zero_sized.go",
    ],
    deps = [
        "//pkg/atomicbitops",
        "//pkg/refs",
        "//pkg/state",
        "//pkg/state/pretty",
    ],
)

go_test(
    name = "tests_test",
    size = "small",
    timeout = "moderate",
    srcs = [
        "array_test.go",
        "bench_test.go",
        "binary_test.go",
        "bool_test.go",
        "float_test.go",
        "graph_test.go",
        "integer_test.go",
        "isomorphism_test.go",
        "load_test.go",
        "map_test.go",
        "netip_test.go",
        "register_test.go",
        "string_test.go",
        "struct_test.go",
        "zero_sized_test.go",
    ],
    embed = [":tests"],
    deps = [
        "//pkg/refs",
        "//pkg/state",
        "//pkg/state/pretty",
        "//pkg/state/wire",
    ],
)

"""Dependencies for virt-template images."""

load("@rules_img//img:pull.bzl", "pull")

# Image digests for virt-template-apiserver
VIRT_TEMPLATE_APISERVER_DIGEST_AMD64 = "sha256:f834efad547c4d726f49adab62916a5b355af2bf90c056c46984ab026fcbe2bc"
VIRT_TEMPLATE_APISERVER_DIGEST_ARM64 = "sha256:4058127d2649c335f62fb5098a0296e1f2547e80612cafa3c7841c595ccd5d3e"
VIRT_TEMPLATE_APISERVER_DIGEST_S390X = "sha256:cd63054853396a0def0e47f271f6f57e928006abe2110c84df658aaf76ecb6fc"
VIRT_TEMPLATE_APISERVER_DIGEST_PPC64LE = "sha256:4bc90b5be5ceedbb5c677c9b1ce62401b5d8e82b2b636720eb4332b771d75ee8"

# Image digests for virt-template-controller
VIRT_TEMPLATE_CONTROLLER_DIGEST_AMD64 = "sha256:72a2b8f1d7fc8552bf40dd6667cbbe9bdda947e290c30aef35da537a63cc0991"
VIRT_TEMPLATE_CONTROLLER_DIGEST_ARM64 = "sha256:b3fb1ace35aa162864e41e957c03c40ab9c153ee6f5d24c6d237653e6d0ec74f"
VIRT_TEMPLATE_CONTROLLER_DIGEST_S390X = "sha256:d7453f58a9994be9022e3c2e0ef72fb1c6d1d65a7a9d079ce9814c1721876fdd"
VIRT_TEMPLATE_CONTROLLER_DIGEST_PPC64LE = "sha256:cd0a603418f89a26be66a1b136e2de2be5ed97cb1aa7f98e35a7fb3c6d0790a5"

def virt_template_images():
    """Pull virt-template images for all architectures."""
    pull(
        name = "virt_template_apiserver",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_AMD64,
        registry = "quay.io",
        repository = "kubevirt/virt-template-apiserver",
    )

    pull(
        name = "virt_template_apiserver_aarch64",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_ARM64,
        registry = "quay.io",
        repository = "kubevirt/virt-template-apiserver",
    )

    pull(
        name = "virt_template_apiserver_s390x",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_S390X,
        registry = "quay.io",
        repository = "kubevirt/virt-template-apiserver",
    )

    pull(
        name = "virt_template_apiserver_ppc64le",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_PPC64LE,
        registry = "quay.io",
        repository = "kubevirt/virt-template-apiserver",
    )

    pull(
        name = "virt_template_controller",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_AMD64,
        registry = "quay.io",
        repository = "kubevirt/virt-template-controller",
    )

    pull(
        name = "virt_template_controller_aarch64",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_ARM64,
        registry = "quay.io",
        repository = "kubevirt/virt-template-controller",
    )

    pull(
        name = "virt_template_controller_s390x",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_S390X,
        registry = "quay.io",
        repository = "kubevirt/virt-template-controller",
    )

    pull(
        name = "virt_template_controller_ppc64le",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_PPC64LE,
        registry = "quay.io",
        repository = "kubevirt/virt-template-controller",
    )

def _virt_template_ext_impl(ctx):
    virt_template_images()
    return ctx.extension_metadata(reproducible = True)

virt_template_ext = module_extension(
    implementation = _virt_template_ext_impl,
)

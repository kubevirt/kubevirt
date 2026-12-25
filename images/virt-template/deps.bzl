"""Dependencies for virt-template images."""

load("@rules_oci//oci:pull.bzl", "oci_pull")

# Image digests for virt-template-apiserver
VIRT_TEMPLATE_APISERVER_DIGEST_AMD64 = "sha256:459cc32571805ab1fbf1becc9ef3acc6c88c96e5fef50d772282f480fb746578"
VIRT_TEMPLATE_APISERVER_DIGEST_ARM64 = "sha256:762bd5327a0fedec4df82059249711e893cc951e81d6e8a9880ad4306d80ee43"
VIRT_TEMPLATE_APISERVER_DIGEST_S390X = "sha256:4033e3b62aeaa19c6d22fffa35f78739653199b91a8680656d54975522c6bd48"

# Image digests for virt-template-controller
VIRT_TEMPLATE_CONTROLLER_DIGEST_AMD64 = "sha256:4592625cd41be7ff0b195b7e8ecc2b8827313385b42d1305dff7c1c044e1c25c"
VIRT_TEMPLATE_CONTROLLER_DIGEST_ARM64 = "sha256:832f08d45aea86c3158f13059d322ae5595eecf547c2a04d9c74277b7ff5d8f9"
VIRT_TEMPLATE_CONTROLLER_DIGEST_S390X = "sha256:d03f2f2cf3b6ac2efcb168e257d5968e00057e396d6b95a70b1287b6bb088065"

def virt_template_images():
    """Pull virt-template images for all architectures."""
    oci_pull(
        name = "virt_template_apiserver",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_AMD64,
        image = "quay.io/kubevirt/virt-template-apiserver",
    )

    oci_pull(
        name = "virt_template_apiserver_aarch64",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_ARM64,
        image = "quay.io/kubevirt/virt-template-apiserver",
    )

    oci_pull(
        name = "virt_template_apiserver_s390x",
        digest = VIRT_TEMPLATE_APISERVER_DIGEST_S390X,
        image = "quay.io/kubevirt/virt-template-apiserver",
    )

    oci_pull(
        name = "virt_template_controller",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_AMD64,
        image = "quay.io/kubevirt/virt-template-controller",
    )

    oci_pull(
        name = "virt_template_controller_aarch64",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_ARM64,
        image = "quay.io/kubevirt/virt-template-controller",
    )

    oci_pull(
        name = "virt_template_controller_s390x",
        digest = VIRT_TEMPLATE_CONTROLLER_DIGEST_S390X,
        image = "quay.io/kubevirt/virt-template-controller",
    )

"""Dependencies for virt-template images."""

load("@rules_oci//oci:pull.bzl", "oci_pull")

# Image digests for virt-template-apiserver
VIRT_TEMPLATE_APISERVER_DIGEST_AMD64 = "sha256:4675f047dcbd0c32f53dc63d993ee644d280d8d563f7c7c28527f96b46d052cc"
VIRT_TEMPLATE_APISERVER_DIGEST_ARM64 = "sha256:94ee19502db986d956d5aad8a3ff4a6151c8f72ea556025477aa0c6cb09a8916"
VIRT_TEMPLATE_APISERVER_DIGEST_S390X = "sha256:1a06c05a0712ed3c6248f66f03c061dbe624d4b064e6d3ab3a21ec32286dfa98"

# Image digests for virt-template-controller
VIRT_TEMPLATE_CONTROLLER_DIGEST_AMD64 = "sha256:e1d9f526dbb20136cdecab90ec4a1c0c048eafd7cba07c1afd3ba5aa9b8992fd"
VIRT_TEMPLATE_CONTROLLER_DIGEST_ARM64 = "sha256:bc93463ebb2cbfb24cf1cf09517d0aac7b5532decd071014af9d49497e45fc95"
VIRT_TEMPLATE_CONTROLLER_DIGEST_S390X = "sha256:c9bbc24d1104e604785ce1ea5089ebaf04a26ed65fc94febe50ba47d87bf6ca3"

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

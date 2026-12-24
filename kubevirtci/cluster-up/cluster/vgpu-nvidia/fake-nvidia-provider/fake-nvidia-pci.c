// SPDX-License-Identifier: GPL-2.0
/* Shared PCI front-end for the fake NVIDIA mdev and SR-IOV providers. */
#include <linux/init.h>
#include <linux/module.h>
#include <linux/pci.h>

#include "fake-nvidia-provider.h"

#define FAKE_NVIDIA_VENDOR_ID 0x10de
#define FAKE_NVIDIA_MDEV_DEVICE_ID 0x1eb8
#define FAKE_NVIDIA_SRIOV_DEVICE_ID 0x26b9

enum fake_nvidia_backend {
	FAKE_NVIDIA_MDEV_PARENT,
	FAKE_NVIDIA_SRIOV_VF,
};

static const struct pci_device_id fake_nvidia_pci_ids[] = {
	{
		PCI_DEVICE(FAKE_NVIDIA_VENDOR_ID, FAKE_NVIDIA_MDEV_DEVICE_ID),
		.driver_data = FAKE_NVIDIA_MDEV_PARENT,
	},
	{
		PCI_DEVICE(FAKE_NVIDIA_VENDOR_ID, FAKE_NVIDIA_SRIOV_DEVICE_ID),
		.driver_data = FAKE_NVIDIA_SRIOV_VF,
	},
	{ }
};
MODULE_DEVICE_TABLE(pci, fake_nvidia_pci_ids);

static int fake_nvidia_probe(struct pci_dev *pdev,
			     const struct pci_device_id *id)
{
	switch (id->driver_data) {
	case FAKE_NVIDIA_MDEV_PARENT:
		return fake_vgpu_mdev_pci_probe(pdev, id);
	case FAKE_NVIDIA_SRIOV_VF:
		return fake_vgpu_sriov_probe(pdev, id);
	default:
		return -ENODEV;
	}
}

static void fake_nvidia_remove(struct pci_dev *pdev)
{
	switch (pdev->device) {
	case FAKE_NVIDIA_MDEV_DEVICE_ID:
		fake_vgpu_mdev_pci_remove(pdev);
		break;
	case FAKE_NVIDIA_SRIOV_DEVICE_ID:
		fake_vgpu_sriov_remove(pdev);
		break;
	}
}

static struct pci_driver fake_nvidia_pci_driver = {
	.name = FAKE_NVIDIA_PCI_DRIVER_NAME,
	.id_table = fake_nvidia_pci_ids,
	.probe = fake_nvidia_probe,
	.remove = fake_nvidia_remove,
	.driver_managed_dma = true,
};

static int __init fake_nvidia_provider_init(void)
{
	int ret;

	ret = fake_vgpu_mdev_register();
	if (ret)
		return ret;

	ret = pci_register_driver(&fake_nvidia_pci_driver);
	if (ret)
		fake_vgpu_mdev_unregister();

	return ret;
}

static void __exit fake_nvidia_provider_exit(void)
{
	pci_unregister_driver(&fake_nvidia_pci_driver);
	fake_vgpu_mdev_unregister();
}

module_init(fake_nvidia_provider_init);
module_exit(fake_nvidia_provider_exit);

MODULE_DESCRIPTION("Synthetic NVIDIA mdev and SR-IOV vGPU provider");
MODULE_LICENSE("GPL");

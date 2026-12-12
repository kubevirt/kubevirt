/* SPDX-License-Identifier: GPL-2.0 */
#ifndef FAKE_NVIDIA_PROVIDER_H
#define FAKE_NVIDIA_PROVIDER_H

#include <linux/pci.h>

#define FAKE_NVIDIA_PCI_DRIVER_NAME "nvidia"

int fake_vgpu_mdev_register(void);
void fake_vgpu_mdev_unregister(void);
int fake_vgpu_mdev_pci_probe(struct pci_dev *pdev,
			     const struct pci_device_id *id);
void fake_vgpu_mdev_pci_remove(struct pci_dev *pdev);

int fake_vgpu_sriov_probe(struct pci_dev *pdev,
			  const struct pci_device_id *id);
void fake_vgpu_sriov_remove(struct pci_dev *pdev);

#endif

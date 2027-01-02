// SPDX-License-Identifier: GPL-2.0
/* Synthetic NVIDIA SR-IOV vGPU VFIO driver for kubevirtci tests.
 * It only binds VFs of the synthetic PF in PCI domain faca.
 * BAR0 is exposed for VFIO plumbing only; GPU registers are not emulated.
 */
#include <linux/module.h>
#include <linux/pci.h>
#include <linux/string.h>
#include <linux/uaccess.h>
#include <linux/vfio.h>
#include <linux/vfio_pci_core.h>
#include <linux/vmalloc.h>

#include "fake-nvidia-provider.h"

#define FAKE_DOMAIN 0xfaca
#define FAKE_VENDOR 0x10de
#define FAKE_DEVICE 0x26b9
#define FAKE_PROFILE 1155
#define FAKE_BAR0_SIZE (16 * 1024 * 1024)

struct fake_vgpu {
	struct vfio_pci_core_device core;
	u32 profile;
	void *bar0; /* Synthetic BAR backing; never expose host physical memory. */
};

static ssize_t fake_vgpu_bar0_rw(struct fake_vgpu *gpu, char __user *buf,
				 size_t count, loff_t *ppos, bool is_write)
{
	u64 offset;
	size_t transferred;

	if (!count)
		return 0;
	if (*ppos < 0)
		return -EINVAL;
	if (VFIO_PCI_OFFSET_TO_INDEX(*ppos) != VFIO_PCI_BAR0_REGION_INDEX)
		return is_write ? vfio_pci_core_write(&gpu->core.vdev,
						       (const char __user *)buf,
						       count, ppos) :
				   vfio_pci_core_read(&gpu->core.vdev, buf,
						      count, ppos);

	offset = *ppos & VFIO_PCI_OFFSET_MASK;
	if (offset > FAKE_BAR0_SIZE || count > FAKE_BAR0_SIZE - offset)
		return -EINVAL;

	if (is_write) {
		transferred = count - copy_from_user(gpu->bar0 + offset, buf, count);
	} else {
		transferred = count - copy_to_user(buf, gpu->bar0 + offset, count);
	}
	if (!transferred)
		return -EFAULT;

	*ppos += transferred;
	return transferred;
}

static ssize_t fake_read(struct vfio_device *vdev, char __user *buf,
			 size_t count, loff_t *ppos)
{
	struct fake_vgpu *gpu = container_of(vdev, struct fake_vgpu, core.vdev);

	return fake_vgpu_bar0_rw(gpu, buf, count, ppos, false);
}

static ssize_t fake_write(struct vfio_device *vdev, const char __user *buf,
			  size_t count, loff_t *ppos)
{
	struct fake_vgpu *gpu = container_of(vdev, struct fake_vgpu, core.vdev);

	return fake_vgpu_bar0_rw(gpu, (char __user *)buf, count, ppos, true);
}

static int fake_get_region_info(struct vfio_device *vdev,
				struct vfio_region_info *info,
				struct vfio_info_cap *caps)
{
	int ret = vfio_pci_ioctl_get_region_info(vdev, info, caps);

	if (ret)
		return ret;

	if (info->index == VFIO_PCI_BAR0_REGION_INDEX)
		info->flags &= ~VFIO_REGION_INFO_FLAG_MMAP;

	return 0;
}

static void fake_close(struct vfio_device *vdev)
{
	struct fake_vgpu *gpu = container_of(vdev, struct fake_vgpu, core.vdev);

	vfio_pci_core_close_device(vdev);
	memzero_explicit(gpu->bar0, FAKE_BAR0_SIZE);
}

static void fake_release(struct vfio_device *vdev)
{
	struct fake_vgpu *gpu = container_of(vdev, struct fake_vgpu, core.vdev);

	vfree(gpu->bar0);
	vfio_pci_core_release_dev(vdev);
}

static int fake_open(struct vfio_device *vdev)
{
	struct fake_vgpu *gpu = container_of(vdev, struct fake_vgpu, core.vdev);
	int ret = vfio_pci_core_enable(&gpu->core);
	if (ret)
		return ret;
	vfio_pci_core_finish_enable(&gpu->core);
	return 0;
}

static const struct vfio_device_ops fake_ops = {
	.name = "fake-nvidia-vgpu-sriov",
	.init = vfio_pci_core_init_dev,
	.release = fake_release,
	.open_device = fake_open,
	.close_device = fake_close,
	.ioctl = vfio_pci_core_ioctl,
	.get_region_info_caps = fake_get_region_info,
	.read = fake_read,
	.write = fake_write,
	.request = vfio_pci_core_request,
	.bind_iommufd = vfio_iommufd_physical_bind,
	.unbind_iommufd = vfio_iommufd_physical_unbind,
	.attach_ioas = vfio_iommufd_physical_attach_ioas,
	.detach_ioas = vfio_iommufd_physical_detach_ioas,
};

static ssize_t current_vgpu_type_show(struct device *dev,
				      struct device_attribute *attr, char *buf)
{
	struct fake_vgpu *gpu = pci_get_drvdata(to_pci_dev(dev));
	return sysfs_emit(buf, "%u\n", READ_ONCE(gpu->profile));
}

static ssize_t current_vgpu_type_store(struct device *dev,
				       struct device_attribute *attr,
				       const char *buf, size_t count)
{
	struct fake_vgpu *gpu = pci_get_drvdata(to_pci_dev(dev));
	u32 profile;
	int ret = kstrtou32(buf, 0, &profile);
	if (ret)
		return ret;
	if (profile != 0 && profile != FAKE_PROFILE)
		return -EINVAL;
	WRITE_ONCE(gpu->profile, profile);
	return count;
}
static DEVICE_ATTR_RW(current_vgpu_type);

static struct attribute *fake_attrs[] = {
	&dev_attr_current_vgpu_type.attr,
	NULL,
};
static const struct attribute_group fake_group = {
	.name = "nvidia",
	.attrs = fake_attrs,
};

int fake_vgpu_sriov_probe(struct pci_dev *pdev,
			  const struct pci_device_id *id)
{
	struct fake_vgpu *gpu;
	int ret;

	if (pci_domain_nr(pdev->bus) != FAKE_DOMAIN || !pdev->is_virtfn)
		return -ENODEV;
	gpu = vfio_alloc_device(fake_vgpu, core.vdev, &pdev->dev, &fake_ops);
	if (IS_ERR(gpu))
		return PTR_ERR(gpu);
	gpu->core.pdev = pdev;
	gpu->bar0 = vzalloc(FAKE_BAR0_SIZE);
	if (!gpu->bar0) {
		vfio_put_device(&gpu->core.vdev);
		return -ENOMEM;
	}
	pci_set_drvdata(pdev, gpu);
	ret = sysfs_create_group(&pdev->dev.kobj, &fake_group);
	if (ret)
		goto err_put;
	ret = vfio_pci_core_register_device(&gpu->core);
	if (ret)
		goto err_group;
	return 0;

err_group:
	sysfs_remove_group(&pdev->dev.kobj, &fake_group);
err_put:
	pci_set_drvdata(pdev, NULL);
	vfio_put_device(&gpu->core.vdev);
	return ret;
}

void fake_vgpu_sriov_remove(struct pci_dev *pdev)
{
	struct fake_vgpu *gpu = pci_get_drvdata(pdev);
	vfio_pci_core_unregister_device(&gpu->core);
	sysfs_remove_group(&pdev->dev.kobj, &fake_group);
	pci_set_drvdata(pdev, NULL);
	vfio_put_device(&gpu->core.vdev);
}

MODULE_DESCRIPTION("Synthetic NVIDIA SR-IOV VFIO vGPU for KubeVirt testing");
MODULE_LICENSE("GPL");

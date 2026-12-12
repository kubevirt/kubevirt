obj-m := fake-nvidia-provider.o
fake-nvidia-provider-y := fake-nvidia-vgpu.o fake-nvidia-sriov.o fake-nvidia-pci.o

KDIR ?= /lib/modules/$(shell uname -r)/build
PWD := $(shell pwd)

all:
	$(MAKE) -C $(KDIR) M=$(PWD) modules

clean:
	$(MAKE) -C $(KDIR) M=$(PWD) clean

.PHONY: all clean

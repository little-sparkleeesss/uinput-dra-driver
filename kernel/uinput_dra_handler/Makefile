# SPDX-License-Identifier: GPL-2.0
# Out-of-tree kbuild makefile.  When invoked by kbuild (KERNELRELEASE set)
# this only declares the module; when invoked directly it forwards to kbuild.

ifneq ($(KERNELRELEASE),)
obj-m += uinput_dra_handler.o
else
KDIR ?= /lib/modules/$(shell uname -r)/build
PWD  := $(shell pwd)

all:
	$(MAKE) -C $(KDIR) M=$(PWD) modules

clean:
	$(MAKE) -C $(KDIR) M=$(PWD) clean
endif

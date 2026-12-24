SHELL := /bin/sh

CLANG ?= clang
BPFTOOL ?= bpftool
BPF_CFLAGS ?= -target bpf -O2 -g -Wall -Wno-missing-declarations -Werror -D__TARGET_ARCH_x86 \
	-I$(CURDIR)/bpf
BPF_EXTRA_CFLAGS ?=
BPF_SRC := bpf/uinput_dra.bpf.c
BPF_OBJ := internal/agent/assets/uinput_dra.bpf.o

SELINUX_TE := deploy/selinux/uinput-dra.te
SELINUX_MOD := deploy/selinux/uinput_dra.mod
SELINUX_PP := deploy/selinux/uinput_dra.pp

.PHONY: all bpf selinux bins test clean
all: bins

bpf: $(BPF_OBJ)

selinux: $(SELINUX_PP)

$(BPF_OBJ): $(BPF_SRC) bpf/uinput_dra.h bpf/vmlinux.h
	@mkdir -p $(dir $@)
	$(CLANG) $(BPF_CFLAGS) $(BPF_EXTRA_CFLAGS) -c $< -o $@.tmp
	@if command -v $(BPFTOOL) >/dev/null 2>&1; then $(BPFTOOL) gen object $@ $@.tmp 2>/dev/null || mv $@.tmp $@; rm -f $@.tmp; else mv $@.tmp $@; fi

$(SELINUX_PP): $(SELINUX_TE)
	@set -e; trap 'rm -f $(SELINUX_MOD) $(SELINUX_PP).tmp' EXIT; \
	checkmodule -M -m -o $(SELINUX_MOD) $(SELINUX_TE); \
	semodule_package -o $(SELINUX_PP).tmp -m $(SELINUX_MOD); \
	mv $(SELINUX_PP).tmp $(SELINUX_PP)

bins: bpf
	CGO_ENABLED=0 GOPROXY=https://mirrors.aliyun.com/goproxy/,direct GOSUMDB=off go build -trimpath -o bin/ ./cmd/...

test: bpf
	go test ./...

clean:
	rm -rf bin $(BPF_OBJ) $(SELINUX_PP) $(SELINUX_MOD)

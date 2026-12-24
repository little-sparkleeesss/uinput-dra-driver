# uinput_dra_handler（可选，full 模式）

仅在 `handlerIsolation` 为 `auto`/`enabled` 且模块已加载时启用。模块 hook `input_attach_handler()`，
使 Pod 拥有的 `input_dev`（由 BPF agent 写入 `input_owner` map）只能附着 `evdev` handler；其他 handler
以 `-ENODEV` 跳过。宿主设备不受影响。

## 接口

- `/sys/module/uinput_dra_handler/parameters/version`：模块版本。
- `/sys/module/uinput_dra_handler/parameters/ready`：`Y`/`N`。仅当 hook 已安装、owner map 已绑定且无
  unknown/missing 归属查找时为 `Y`。
- `/sys/module/uinput_dra_handler/parameters/reason`：状态原因。
- `/sys/module/uinput_dra_handler/parameters/stats`：计数器。
- 加载参数：`target_addr=0x... target_name=...`。目标函数可能被编译器改名（如
  `input_attach_handler.isra.0`），需从 `/proc/kallsyms` 解析后传入。
- `/dev/uinput_dra_handler` 上的 `UINPUT_DRA_IOC_BIND_MAP`（`_IOW('U', 1, __u32)`）：绑定 agent 的
  `input_owner` BPF map fd；agent 启动后自动调用。

## 构建 / 安装

在节点上以 root 执行（需 `dkms`、匹配内核的 `kernel-devel`、`gcc`/`make`、`kmod`）：

```sh
sudo sh deploy/host/install.sh --kernel-module
# 可选：--module-source DIR、--module-name NAME
```

脚本完成：暂存源码到 `/usr/src/uinput_dra_handler-0.1.0/`，执行 `dkms add/build/install -k $(uname -r)`，
解析 `input_attach_handler`，并用 `insmod target_addr=... target_name=...` 加载。内核升级后重新运行。

手动等价步骤：

```sh
sudo mkdir -p /usr/src/uinput_dra_handler-0.1.0
sudo cp -a kernel/uinput_dra_handler/. /usr/src/uinput_dra_handler-0.1.0/
sudo dkms add -m uinput_dra_handler -v 0.1.0
sudo dkms build -m uinput_dra_handler -v 0.1.0 -k "$(uname -r)" --force
sudo dkms install -m uinput_dra_handler -v 0.1.0 -k "$(uname -r)" --force
awk '$2 ~ /^[tT]$/ && $3 ~ /^input_attach_handler/ && $3 !~ /\.cold$/ && $1 !~ /^0+$/ {print $1, $3}' /proc/kallsyms
sudo insmod /lib/modules/"$(uname -r)"/updates/dkms/uinput_dra_handler.ko \
  target_addr=0x<addr> target_name=<name>
```

不支持的架构或变更的内核会在加载自检时失败并报告 `ready=N`。已验证范围：x86_64、Linux 7.2.x（Fedora 45）。

## 卸载

```sh
sudo rmmod uinput_dra_handler
sudo sh deploy/host/install.sh --uninstall --kernel-module
```

第一条移除 kprobe hook、misc 设备与 BPF map 引用，回到 baseline；第二条额外移除 DKMS 注册并删除暂存源码。

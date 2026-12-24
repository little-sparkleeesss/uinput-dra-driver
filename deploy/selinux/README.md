# uinput-dra 的 SELinux 策略

`uinput-dra.te` 为策略源码；`make selinux` 生成 `uinput_dra.pp`（不入库）。Fedora 45 targeted 策略、
SELinux Enforcing 的节点必须安装该模块。

目标环境标签：

| 路径 | SELinux 类型 |
|---|---|
| `/dev/uinput`、`/dev/input/event*` | `event_device_t` |
| `/dev/uhid` | `uhid_device_t` |
| `/dev/input/mice` | `mouse_device_t` |
| `/dev/input` 目录 | `device_t`（`by-id` 文件为 `event_device_t`） |
| `/run/udev`、`/run/udev/data` | `udev_var_run_t` |
| 容器内 CDI 创建的 `/dev/uinput`、`/dev/uhid` | `container_file_t` |

基础 `container-selinux` 不允许 `container_t` 打开 `event_device_t`，因此本模块放行 Pod 访问输入设备。
该模块只处理 SELinux 层：跨 Pod/宿主隔离与 legacy 设备限制仍由 BPF LSM 与 device cgroup 决定，SELinux
无法区分 Pod 归属。

## 允许的权限

- `container_t` 对 `event_device_t:chr_file`、`uhid_device_t:chr_file`：
  `getattr ioctl lock map open read write`
- `container_t` 对 `event_device_t:dir`、`device_t:dir`：`getattr open read search`
- `container_t` 对 `udev_var_run_t`：目录 `getattr open read search`，文件 `getattr map open read`，
  lnk_file `getattr read`

不授予：`mouse_device_t`（`/dev/input/mice`）、joydev、宿主块设备、`/run/udev` 写权限。

Fedora 45 无 `container_devtmpfs_t`；容器设备节点为 `container_file_t`，基础策略已允许 `container_t`
create/read/write/ioctl 与 `mknod`。

## 安装

在每个 SELinux Enforcing 节点以 root 执行其一：

```sh
sudo sh deploy/host/install.sh --selinux
sudo sh deploy/host/install.sh --selinux --selinux-pkg /path/to/uinput_dra.pp
```

或手动：

```sh
checkmodule -M -m -o /tmp/uinput_dra.mod deploy/selinux/uinput-dra.te
semodule_package -o /tmp/uinput_dra.pp -m /tmp/uinput_dra.mod
sudo semodule -i /tmp/uinput_dra.pp
semodule -l | grep '^uinput_dra'
```

`install.sh --selinux` 优先安装已有 `deploy/selinux/uinput_dra.pp`，否则编译 `.te`（需 `checkmodule`、
`semodule_package`）。

## 验证

- `getenforce` 为 Enforcing；Pod 标签 `system_u:system_r:container_t:s0:cX,cY`。
- Pod 打开自己 Pod 的 eventN 成功；打开宿主 event0 返回 EACCES 且无新 AVC（BPF LSM 拒绝）。
- 打开 `/dev/input/mice` 被拒（SELinux + BPF LSM）。
- `mknod`/bind-mount 自己的 minor 成功，其他/宿主 minor 返回 EACCES 且无新 AVC。
- agent/plugin 使用 `seLinuxOptions.type: spc_t`（agent 同时 privileged；plugin 非特权、drop ALL
  capabilities、无 hostPID/hostNetwork），进程域为 `spc_t`。策略模块额外允许 k3s 的
  `unconfined_service_t` runc 向 `spc_t` 转换（含 `allowPrivilegeEscalation: false` 的
  `nnp_transition`），否则 plugin 容器无法启动。

AppArmor 节点需自行提供等价 profile。

## 移除

```sh
semodule -r uinput_dra
```

移除后 container_t 失去 `event_device_t` 访问权限。

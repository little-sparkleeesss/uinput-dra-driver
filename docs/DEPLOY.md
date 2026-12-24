# 部署、运维与排障

## 1. 节点前提

- Linux 内核（目标 7.2.x）：`CONFIG_BPF_SYSCALL`、`CONFIG_BPF_LSM`、`CONFIG_DEBUG_INFO_BTF`、
  `CONFIG_KPROBES`、`CONFIG_KPROBE_EVENTS`、`CONFIG_KALLSYMS_ALL`、`CONFIG_CGROUP_BPF`、
  `CONFIG_CGROUP_DEVICE`、`CONFIG_USER_NS`（如需）；`/sys/kernel/security/lsm` 含 `bpf`；
  `/sys/kernel/btf/vmlinux` 可读；cgroup v2 挂载于 `/sys/fs/cgroup`；`/sys/fs/bpf` 可挂载
  （`install.sh` 会自动挂载）；kernel lockdown 为 `[none]`。
- 宿主输入基线（不满足则 agent/plugin 未就绪）：
  - `/dev/uinput` 10:223、`/dev/uhid` 10:239 为字符设备；
  - `/dev/input` 可遍历，`/dev/input/event*` 属组为 `input` 且组可读写（`root:input 0660` 等价）；
  - `/etc/group` 中存在 `input` 组（gid 动态解析）；
  - `/run/udev` 与 `/run/udev/data` 非 root 可读/可进入（如 0755，数据文件 0644）；
  - 容器默认 `/sys` 可读（未 mask `/sys/devices/virtual/input`、`/sys/class/input`）。
- Kubernetes：k3s 1.38（`resource.k8s.io/v1` DRA）或同版本 Kubernetes；containerd 2.3.8（k3s
  `v1.38.0-rc1+k3s1` 内置 `v2.3.8-k3s1` 已验证）；需要 `/var/lib/kubelet/plugins` 与
  `/var/lib/kubelet/plugins_registry`。
- SELinux（Fedora 45 targeted，Enforcing）：`make selinux` 生成 `deploy/selinux/uinput_dra.pp`；
  节点上执行 `sudo sh deploy/host/install.sh --selinux` 或 `semodule -i <uinput_dra.pp>`。
  AppArmor 节点需自行提供等价 profile。
- 可选内核模块（full 模式，`handlerIsolation: auto|enabled`）：宿主需预装 `dkms`、匹配运行内核的
  `kernel-devel`（`/lib/modules/$(uname -r)/build` 可用）、`gcc`/`make` 和 `kmod`：
  ```sh
  sudo dnf install dkms kernel-devel-$(uname -r) kernel-devel-matched-$(uname -r) gcc make kmod
  ```
  在节点执行 `sudo sh deploy/host/install.sh --kernel-module` 构建并加载（不携带预编译 `.ko`；
  手工步骤见 `kernel/uinput_dra_handler/README.md`）。内核升级后需重新执行。构建/签名失败时
  `auto` 回 baseline、`enabled` fail-closed；Secure Boot 需宿主配置 MOK 签名。
- 离线/受限网络：k3s 需要 pause 镜像 `docker.io/rancher/mirrored-pause:3.10.2` 与业务镜像；
  导入示例：`k3s ctr images import <tar>`。

## 2. 构建镜像

构建产物（均加入 `.gitignore`）：`make bpf` 生成 `internal/agent/assets/uinput_dra.bpf.o`
（需 `clang` 与 libbpf 头文件，详见 `README.md`）；`make selinux` 生成 `deploy/selinux/uinput_dra.pp`
（需 `checkmodule`、`semodule_package`）；`make bins` 生成 `bin/` 静态二进制。

节点镜像（scratch，供两个 DaemonSet 使用，仅含 agent/plugin/ctl）。`.work/` 为示例临时目录：

```sh
make selinux
make bins
R=.work/rootfs-node
mkdir -p $R/usr/local/bin $R/tmp
install -m755 bin/uinput-dra-{agent,plugin,ctl} $R/usr/local/bin/
chmod 1777 $R/tmp
python3 test/images/build_image.py --rootfs $R \
  --tag docker.io/library/uinput-dra-node:v1 --out uinput-dra-node-v1.tar \
  --entrypoint /usr/local/bin/uinput-dra-agent --cmd '["--version"]'
```

宿主侧安装产物不进入节点镜像；按以下相对布局拷贝到节点（如 `/tmp/uinput-dra-host/`）：

```sh
HOST_BUNDLE=.work/uinput-dra-host
rm -rf "$HOST_BUNDLE"
mkdir -p "$HOST_BUNDLE/bin" "$HOST_BUNDLE/deploy/host" \
  "$HOST_BUNDLE/deploy/selinux" "$HOST_BUNDLE/kernel"
install -m755 bin/uinput-dra-runc "$HOST_BUNDLE/bin/"
install -m755 deploy/host/install.sh "$HOST_BUNDLE/deploy/host/"
install -m644 deploy/selinux/uinput_dra.pp "$HOST_BUNDLE/deploy/selinux/"   # 或只拷贝 uinput-dra.te
cp -r kernel/uinput_dra_handler "$HOST_BUNDLE/kernel/"
# scp -r .work/uinput-dra-host node:/tmp/
```

测试工作负载镜像（入口 `uinput-dra-testctl`；`/tmp` 1777 供 mknod/bind-mount 测试）：

```sh
mkdir -p .work/rootfs-testctl/bin .work/rootfs-testctl/tmp .work/rootfs-testctl/var/tmp
install -m755 bin/uinput-dra-testctl .work/rootfs-testctl/bin/
chmod 1777 .work/rootfs-testctl/tmp .work/rootfs-testctl/var/tmp
python3 test/images/build_image.py --rootfs .work/rootfs-testctl \
  --tag docker.io/library/uinput-test:v1 --out uinput-test-v1.tar \
  --entrypoint /bin/uinput-dra-testctl --cmd '["sleep","--ms","3600000"]'
```

热插拔测试镜像构建见 `test/README.md`（测试机内编译 `test/hotplug/*.c` 后打包）。使用镜像仓库时修改
DaemonSet 的 `image:`；VM/离线测试 `k3s ctr images import` 后保持 `imagePullPolicy: IfNotPresent`。

## 3. 部署

每节点以 root 执行宿主侧安装并手动重启一次运行时：

```sh
sudo sh /tmp/uinput-dra-host/deploy/host/install.sh --selinux
# full 模式加 --kernel-module：
# sudo sh /tmp/uinput-dra-host/deploy/host/install.sh --selinux --kernel-module
sudo systemctl restart k3s     # 或 k3s-agent；stock containerd 则重启 containerd
```

`install.sh` 的详细行为与参数见 `deploy/host/README.md`；任一前置条件失败会报错退出。

```sh
kubectl apply -f deploy/manifests/rbac.yaml
kubectl apply -f deploy/manifests/deviceclass.yaml
kubectl apply -f deploy/manifests/resourceclaimtemplate.yaml
kubectl apply -f deploy/manifests/daemonset.yaml
kubectl -n kube-system rollout status ds/uinput-dra-agent ds/uinput-dra-node
```

`daemonset.yaml` 包含两个 DaemonSet：
- `uinput-dra-agent`（容器 `agent`）：`hostPID`/`hostNetwork` + `privileged`；只读挂载宿主
  `/sys`、`/dev`、`/run/udev`、`/etc/group`，读写 `/sys/fs/bpf` 与 `/var/lib/uinput-dra`；不挂载
  ServiceAccount token。加载 pinned BPF 对象（首次 sweep 宿主既有 event 为 Host）后进入 ready。
- `uinput-dra-node`（容器 `plugin`）：非特权（drop ALL capabilities、无 hostPID/hostNetwork），
  使用 ServiceAccount `uinput-dra-node`；只读挂载宿主 `/dev`、`/run/udev`、`/etc/group`，读写
  state/CDI/kubelet plugin 目录；注册 kubelet 并发布 ResourceSlice（设备 `input`，容量 `sessions`，
  默认 64，`--capacity=N` 可调）。
- `--handler-isolation=auto|enabled|disabled`（agent args，默认 `auto`）：读取
  `/sys/module/uinput_dra_handler/parameters/*`。模块已加载且绑定就绪时 `full`；否则 `auto` 回
  baseline 并上报原因，`enabled` 使 agent 不 ready（插件撤销 ResourceSlice / Prepare 失败），
  `disabled` 保持 baseline（不自动卸载模块，需手动 `rmmod uinput_dra_handler`）。
- 运行中启用 full 时，已有 Pod 虚拟设备注销前 agent 报 `waitingForExistingPodDevices` 且保持
  baseline；旧设备销毁/重建后自动转 full。

## 4. 验证与观测

```sh
AGENT=$(kubectl -n kube-system get pod -l app.kubernetes.io/name=uinput-dra-agent -o name | head -1)
kubectl -n kube-system exec $AGENT -c agent -- /usr/local/bin/uinput-dra-ctl status
kubectl -n kube-system exec $AGENT -c agent -- /usr/local/bin/uinput-dra-ctl owners
kubectl get resourceslices; kubectl get deviceclass; kubectl get resourceclaimtemplate -n default
sudo install -m755 bin/uinput-dra-testctl /tmp/uinput-dra-testctl
sudo python3 test/e2e/verify.py      # 节点 root 运行；需已部署 DaemonSet/DeviceClass/Template
sudo python3 test/e2e/verify_module.py   # 需已用 --kernel-module 安装/加载模块
```

- `status` 输出包含 `ready/reasons`、kernel/host 前提、links、handlerIsolation、registeredPods、
  maps/stats。
- 可选模块：
  ```sh
  cat /sys/module/uinput_dra_handler/parameters/{version,ready,reason,stats}
  dkms status
  ```
  手动 `insmod` 后 `ready=N / owner map 未绑定（等待 agent）`，agent 绑定后变为
  `ready=Y / hook 已安装且 owner map 已绑定`；`stats` 中 `unknown`/`missing`/`lookup_err` 应为 0。
- 业务 Pod：`kubectl exec <pod> -- /bin/uinput-dra-testctl info/probe`；bundle 注入见
  `/run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io/<cid>/config.json`。
- 节点事件（ResourceClaim/Node）与 agent/plugin 日志给出节点、claim UID、Pod UID 与原因。

## 5. 容器运行时配置

drop-in 内容与 stock containerd 的 `imports` 配置见 [deploy/host/README.md](../deploy/host/README.md)。
k3s 需启用 `--selinux`（或配置 `selinux: true`）才会给业务 Pod 打 `container_t` 标签；否则仍要求
BPF LSM 就绪，不产生 AVC。

## 6. 升级、回滚、卸载

- 升级 DaemonSet：更新镜像/清单；agent 新 link 先 attach/pin 再删除旧 pin，maps/state 复用，
  旧 agent 退出不删 pin。
- 升级宿主侧产物：重新拷贝包装器/策略/模块源码并执行 `install.sh --selinux`（按需
  `--kernel-module`），按提示手动重启 k3s/containerd。
- 模块回滚：agent args 改 `--handler-isolation=disabled` 或手动 `sudo rmmod uinput_dra_handler`；
  彻底清理执行 `sudo sh deploy/host/install.sh --uninstall --kernel-module`。
- 卸载：
  ```sh
  kubectl delete ds -n kube-system uinput-dra-agent uinput-dra-node
  sudo rm -rf /sys/fs/bpf/uinput-dra     # 可选：停止 agent 后移除 pinned 状态
  sudo sh deploy/host/install.sh --uninstall --selinux --kernel-module
  sudo systemctl restart k3s             # 或 containerd，使 BinaryName 恢复
  kubectl delete -f deploy/manifests/rbac.yaml -f deploy/manifests/deviceclass.yaml \
                 -f deploy/manifests/resourceclaimtemplate.yaml
  ```
  卸载前将业务 Pod 迁回原输入方式；残留 pinned LSM 期间访问规则仍生效。
- 节点重启：bpffs/状态自然清空，宿主安装产物保留；DaemonSet 与业务 Pod 重新 Prepare，旧 CDI 自动清理。

## 7. 常见问题

- **agent 未就绪**：查看 `status` 的 `reasons`（输入组、`/dev` 权限、`/run/udev`、cgroup2/BTF/LSM、
  BPF 加载、uevent 中继需 hostNetwork+hostPID、pin 被删）。
- **Pod Pending**：容量耗尽（增加 `--capacity` 或释放 claim）或 DeviceClass selector 不匹配。
- **Pod 内 open eventN 返回 EACCES**：BPF LSM（`owners`/stats）、device cgroup（wrapper 未生效 →
  检查 bundle `linux.resources.devices` 与是否重启加载 drop-in）、SELinux（AVC；检查
  `semodule -l | grep uinput_dra`，未安装则执行 `install.sh --selinux`）。
- **动态 eventN 未通知容器内 libinput**：确认 agent 为 hostNetwork+hostPID，日志含
  `uevent 中继正在监听宿主 udev 组`；检查中继子进程是否在 Pod netns。
- **`/dev/input` 不显示新设备**：检查宿主 eventN 与容器 `/sys/class/input/eventN/dev`，以及 bundle
  `config.json` 中的 `/dev/input` 挂载。
- **SELinux 策略编译**：`make selinux` 生成 `deploy/selinux/uinput_dra.pp`（Fedora 45 targeted）；其他策略
  版本的编译方式见 `deploy/selinux/README.md`。

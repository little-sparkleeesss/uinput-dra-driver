# uinput DRA 节点驱动（DRA + CDI + eBPF / SELinux / LSM）

面向 k3s 1.38 + containerd 2.3.8 的节点级输入设备 DRA 驱动。通过 `resource.k8s.io/v1` DRA 与 CDI 为
非 root 容器注入 `/dev/uinput`、`/dev/uhid`、`/dev/input`、`/run/udev` 及宿主 `input` 组；eBPF 跟踪
设备创建者归属，并在 `file_open` LSM hook 按 inode `rdev`（major 13 minor）做访问控制；支持 SELinux
强制模式、containerd 设备 cgroup 动态放行、eventN 热插拔通知，以及可选的 DKMS 内核模块（full 模式）。

## 主要行为

- 两个 DaemonSet：`uinput-dra-agent`（`privileged` + hostPID/hostNetwork，负责 BPF/udev 中继）与
  `uinput-dra-node`（plugin，非特权、无 hostPID/hostNetwork）。
- 宿主侧准备（包装器、drop-in、bpffs、SELinux、可选内核模块）由节点 root 手动执行
  `deploy/host/install.sh` 完成，运行时重启手动执行。
- 容器可用任意非 root uid/gid；Pod manifest 不写死 uid/gid、宿主 `input` gid 或设备号，设备与目录
  全部由 DRA/CDI 注入。
- 并发容量由 `ResourceSlice` 的 `capacity.sessions` 管理；同 Pod 多 claim 去重，同 claim 多 Pod 按
  Pod UID 分别登记。
- 访问控制按 `(major 13, minor)` 判定，覆盖 bind mount、`mknod`、hardlink、`/proc/<pid>/root`；
  归属未知或表缺失时 fail-closed。
- 动态创建的 `eventN` 无需重启即可被容器内 libinput/udev 识别。
- 归属表、LSM 程序/链接为 pinned BPF 状态，agent/plugin 重启与升级时保留并原子交接；节点重启后清空。
- 可选内核模块在 `input_attach_handler` 入口仅放行 Pod 设备的 `evdev` handler，宿主设备行为不变。

## 运行模式（`handlerIsolation`）

- `auto`（默认）：模块就绪且无遗留非 Host 设备时进入 `full`；否则回 `baseline` 并上报原因。
  已有 Pod 设备注销前保持 `baseline` 并报告 `waitingForExistingPodDevices`。
- `enabled`：要求 full；模块未就绪时 agent 不健康、ResourceSlice 撤销、新 claim Prepare 失败。
- `disabled`：不绑定模块，保持 `baseline`（不自动卸载已加载模块；手动 `rmmod uinput_dra_handler`）。
- `baseline` 风险：Pod 虚拟键盘可经宿主 VT/sysrq 触发控制台输入/重启（有活动 VT 登录会话时可注入
  宿主命令）；宿主可经 legacy 聚合节点读取 Pod 事件。启用 full 可关闭这些通路。
- full 依赖宿主 `dkms`、匹配内核的 `kernel-devel`、`gcc`/`make`、`kmod`，Secure Boot 需配置 MOK；
  已验证 x86_64 + Linux 7.2.x。

## 组件

| 组件 | 路径 | 说明 |
|---|---|---|
| DRA node plugin | `cmd/uinput-dra-plugin`, `internal/plugin`, `internal/cdi` | kubelet plugin、ResourceSlice、CDI spec、状态与 reconcile、事件 |
| eBPF agent | `cmd/uinput-dra-agent`, `cmd/uinput-dra-ctl`, `internal/agent`, `bpf/` | CO-RE kprobe/fentry + BPF LSM；归属/minor 表、sweep、pinned link、udev 中继、VT 检测 |
| runc 包装器 | `cmd/uinput-dra-runc`, `internal/wrapper` | 为带 `UINPUT_DRA_INPUT=1` 的容器注入 device cgroup 放行规则 |
| 宿主安装脚本 | `deploy/host/install.sh` | 手动安装包装器/drop-in/目录/bpffs、可选 SELinux 策略与内核模块 |
| 可选内核模块 | `kernel/uinput_dra_handler/` | kprobe hook `input_attach_handler`，仅放行 Pod 设备的 evdev handler |
| 测试负载 | `cmd/uinput-dra-testctl`, `internal/testapp` | uinput/uhid 创建、open/probe/mknod/bind-mount/info |
| 部署 | `deploy/manifests/`, `deploy/host/`, `deploy/selinux/` | DaemonSet、RBAC、DeviceClass、ClaimTemplate、脚本与 SELinux 策略源码 |
| 测试 | `test/e2e/`, `test/hotplug/`, `test/images/`, `test/vm/` | e2e 脚本、libinput/libudev 程序、镜像构建器、VM 说明 |

## 快速构建

Go 1.27+；依赖可用镜像 `GOPROXY=https://mirrors.aliyun.com/goproxy/,direct GOSUMDB=off`。构建产物均已
加入 `.gitignore`，`make bins` 与 `make test` 会自动先执行 `make bpf`：

```sh
make bpf          # bpf/uinput_dra.bpf.c -> internal/agent/assets/uinput_dra.bpf.o（需 clang + libbpf 头文件）
make selinux      # deploy/selinux/uinput-dra.te -> uinput_dra.pp（需 checkmodule + semodule_package）
make bins         # 构建全部 Go 命令 -> bin/
make test         # go test ./...
```

`make bpf` 可用 `CLANG=...` 覆盖编译器、`BPF_EXTRA_CFLAGS=-I/path/to/linux/tools/lib` 指定头文件路径；
直接运行 `go test ./...` 前需先生成 BPF 对象。

## 部署与测试

1. 节点需为 k3s 1.38 + containerd 2.3.8，内核开启 BPF LSM/BTF/kprobes/cgroup v2；镜像构建、宿主产物
   打包与节点前提见 [docs/DEPLOY.md](docs/DEPLOY.md)。
2. 每节点以 root 执行并重启运行时：

   ```sh
   sudo sh deploy/host/install.sh --selinux             # full 模式加 --kernel-module
   sudo systemctl restart k3s                           # 或 k3s-agent / containerd
   ```

3. 应用 `deploy/manifests/{rbac,deviceclass,resourceclaimtemplate,daemonset}.yaml`；业务 Pod 引用
   `ResourceClaimTemplate` 与容器 `resources.claims`。
4. 端到端测试（节点 root，导入 `uinput-test:v1`，拷贝 `bin/uinput-dra-testctl` 到
   `/tmp/uinput-dra-testctl`）：

   ```sh
   sudo python3 test/e2e/verify.py
   sudo python3 test/e2e/verify_module.py   # 需已用 --kernel-module 安装并加载模块
   ```

## 文档

- [docs/DEPLOY.md](docs/DEPLOY.md)：节点前提、镜像构建、部署、观测、升级/回滚/卸载、排障。
- [deploy/host/README.md](deploy/host/README.md)：包装器与宿主安装脚本。
- [deploy/selinux/README.md](deploy/selinux/README.md)：SELinux 策略。
- [kernel/uinput_dra_handler/README.md](kernel/uinput_dra_handler/README.md)：可选内核模块。
- [test/README.md](test/README.md)：测试脚本、工具与镜像构建。
- `vmkit/`：VM 测试子模块（`git submodule update --init vmkit`），见 [vmkit/README.md](vmkit/README.md)
  与 [test/vm/README.md](test/vm/README.md)。

## 许可

本项目以 [MIT License](LICENSE) 发布。以下部分例外：

- `bpf/` 与 `kernel/` 下的 eBPF 程序和内核模块采用 GPL-2.0（见各文件 SPDX 标识），
  以兼容 BPF helper 与内核模块的许可证要求；这些文件按其自身标识的 GPL-2.0 发布。
- `vmkit/` 为独立子模块，遵循其自身的 MIT 许可（见 [vmkit/LICENSE](vmkit/LICENSE)）。

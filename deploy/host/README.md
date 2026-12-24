# 宿主侧安装（uinput-dra runc 包装器）

宿主侧准备全部手动执行：在节点上以 root 运行 `install.sh`，再自行重启 k3s/containerd（脚本不会重启服务）。
- 安装包装器：`/usr/local/bin/uinput-dra-runc` 是 `runc` 的透明替代，仅对带标记的 `create`/`run`
  bundle 注入 device cgroup 规则。
- 可选内核模块（full 模式）：`--kernel-module` 构建并加载模块，步骤见下文“安装”第 7 步。

## 文件

| 路径 | 用途 |
|---|---|
| `install.sh` | 节点安装/卸载脚本（POSIX `sh`，root） |
| `deploy/selinux/uinput-dra.te` | SELinux 策略源码；`make selinux` 生成 `uinput_dra.pp`（不入库） |
| `bin/uinput-dra-runc` | 包装器二进制，由 `cmd/uinput-dra-runc` 构建（不入库） |
| `/etc/uinput-dra/runc.json` | 安装脚本写入：`{"realRunc":"<path>"}` |
| `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/99-uinput-dra.toml` | k3s drop-in |
| `/etc/containerd/config.toml.d/99-uinput-dra.toml` | stock containerd drop-in（需手动配置 `imports`，见下文） |

## 构建

```sh
make bins
# 或：
CGO_ENABLED=0 GOPROXY=https://mirrors.aliyun.com/goproxy/,direct GOSUMDB=off \
  go build -trimpath -o bin/uinput-dra-runc ./cmd/uinput-dra-runc
```

## 安装

在节点上以 root 运行：

```sh
sh deploy/host/install.sh --install
# 选项：
#   --bindir DIR         包装器安装目录（默认 /usr/local/bin）
#   --runc PATH          显式指定真实 runc（跳过自动探测）
#   --config-dir DIR     runc.json 目录（默认 /etc/uinput-dra）
#   --binary PATH        包装器二进制（默认 <repo>/bin/uinput-dra-runc）
#   --selinux            SELinux 启用时安装策略（优先用已有 deploy/selinux/uinput_dra.pp，
#                        否则编译 deploy/selinux/uinput-dra.te）
#   --selinux-pkg FILE   显式指定预编译 .pp（配合 --selinux）
#   --kernel-module      构建并加载可选的 handler-isolation 内核模块（full 模式）
#   --module-source DIR  DKMS 模块源码（默认 <repo>/kernel/uinput_dra_handler）
#   --module-name NAME   内核模块名（默认 uinput_dra_handler）
```

脚本幂等，只操作自己的文件；步骤：

1. 创建 `/var/run/cdi`（0755）、`/var/lib/uinput-dra`（0750）、配置目录（0755）。
2. 若 `/proc/mounts` 未显示 bpffs，则挂载 `/sys/fs/bpf`（`mount -t bpf bpf /sys/fs/bpf`），失败即退出。
3. 原子安装包装器到 `<bindir>/uinput-dra-runc`（0755）。
4. 探测真实 runc 并原子写 `<config-dir>/runc.json`（0644）：显式 `--runc` 优先；否则保留已有的有效
   `realRunc`；否则按 `/var/lib/rancher/k3s/data/current/bin/runc`、`/usr/bin/runc`、
   `/usr/local/bin/runc`、`PATH` 中的 `runc` 顺序取第一个可用项（排除包装器自身）。
5. 原子写入两个 drop-in（0644，仅 `99-uinput-dra.toml`）：k3s 与 `/etc/containerd/config.toml.d/`。
6. `--selinux`：SELinux 启用时安装 `uinput_dra` 模块；禁用则跳过。优先直接安装存在的
   `deploy/selinux/uinput_dra.pp` 或 `--selinux-pkg`，否则用 `checkmodule` + `semodule_package` 编译源码。
7. `--kernel-module`：暂存源码、DKMS 构建安装、解析 `input_attach_handler`（优先精确符号，跳过
   `.isra.0` 等克隆与 `.cold`）并 `insmod target_addr=... target_name=...`；已加载同版本模块直接复用，
   旧版本或无 `target_addr` 的自动加载模块先卸载再加载。agent 启动后绑定 `input_owner` map（`ready=Y`）。
8. 打印是否需要重启 k3s/containerd。**脚本不重启服务，也不修改宿主 `/dev`、udev 规则或 `/etc/group`。**
   内核模块构建需要宿主预装 `dkms`、匹配内核的 `kernel-devel`、编译器与 `kmod`。

## k3s 集成

drop-in 内容：

```toml
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
  BinaryName = "/usr/local/bin/uinput-dra-runc"
```

安装后必须重启 k3s（server：`systemctl restart k3s`；agent：`systemctl restart k3s-agent`；单节点用 `k3s`）。
k3s 1.38 会将 `/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/*.toml` 合并进
`config-v3.toml`；重启后带标记的 Pod bundle 含有注入的 device-cgroup 规则。

## stock containerd 集成

containerd v2.x 不自动读取 `config.toml.d`，需在 `/etc/containerd/config.toml` 顶部（任何 `[table]` 之前）加：

```toml
imports = ["/etc/containerd/config.toml.d/*.toml"]
```

然后重启 `containerd`。也可直接把 `[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]`
下的 `BinaryName = "<bindir>/uinput-dra-runc"` 合并进 `config.toml`。

## 包装器行为

- **真实 runc 解析**：`UINPUT_DRA_RUNC_CONFIG` 覆盖配置路径（测试用），默认 `/etc/uinput-dra/runc.json`。
  配置存在但不可读/格式错误、`realRunc` 为空或相对路径、不可执行、或指向包装器自身均为致命错误（不静默回退）；
  仅文件缺失时回退到候选列表。通过 inode 比较避免自调用。
- **子命令**：只检查 `create`/`run`；解析全局参数及 `--bundle`/`-b`（`--bundle DIR`、`--bundle=DIR`、
  `-b DIR`、`-b=DIR`，最后一个生效，省略/为空表示当前工作目录）。`--help`/`-h` 与其他子命令原样透传。
- **标记**：`process.env` 中精确存在 `UINPUT_DRA_INPUT=1`；否则不写 `config.json`。
- **注入**：`linux.resources.devices` 存在时按序追加以下规则，除非已有规则覆盖它们
  （`allow:true`、`type:"c"`、access 覆盖 `r`+`w`+`m`、major 匹配，major-13 通配规则允许 minor 为 null/缺失；
  其余字段与未知字段原样保留；三条均已满足时不重写文件）：

  ```json
  {"allow":true,"type":"c","major":13,"access":"rwm"}
  {"allow":true,"type":"c","major":10,"minor":223,"access":"rwm"}
  {"allow":true,"type":"c","major":10,"minor":239,"access":"rwm"}
  ```

  `linux.resources.devices` 缺失或为 `null` 时写入显式白名单：全拒绝基础规则
  `{"allow":false,"access":"rwm"}`、containerd v2.3.8 `WithDefaultUnixDevices` 的 9 条规则
  （`/dev/null` 1:3、`/dev/random` 1:8、`/dev/full` 1:7、`/dev/tty` 5:0、`/dev/zero` 1:5、
  `/dev/urandom` 1:9、`/dev/console` 5:1、`/dev/pts/*` 136:*、`/dev/ptmx` 5:2），再追加上述三条。
  显式空数组 `[]` 只追加三条注入规则。
- **原子写入**：同目录临时文件，保留权限位，尽力保留属主，`fsync` 后重命名；失败清理临时文件。
- **fail-closed**：`create`/`run` 的 `config.json` 缺失、不可读、格式或类型无效、或写入失败时，
  以 exit 1 报错且不执行真实 runc。
- **执行**：`syscall.Exec(realRunc, append([]string{realRunc}, 原始参数...), os.Environ())`，参数与环境变量原样转发。

## 卸载 / 回滚

```sh
sh deploy/host/install.sh --uninstall [--config-dir DIR] [--selinux] [--kernel-module]
```

幂等删除两个 drop-in 与 `<config-dir>/runc.json`；`--selinux` 移除 `uinput_dra` 策略；`--kernel-module`
卸载 `uinput_dra_handler`、删除 DKMS 注册并清理暂存源码。目录与包装器二进制保留（重启前 containerd 仍可能引用它）。
之后：

1. 重启 k3s（`systemctl restart k3s` / `k3s-agent`）或 stock `containerd`。
2. 可选：`rm -f /usr/local/bin/uinput-dra-runc`；stock containerd 再删除 `config.toml` 中的 `imports` 行。

## 限制

- 不自行注入 `UINPUT_DRA_INPUT=1`；依赖 containerd/CDI。
- device cgroup 只是一层；eBPF LSM 与可选内核模块仍是权威判定，包装器不能授予被它们或 DAC 拒绝的访问。
- 安装脚本的 runc 候选列表与包装器回退列表需同步维护。

# VM 测试环境（vmkit）

vmkit 以子模块形式位于仓库 `vmkit/`（克隆仓库后运行 `git submodule update --init vmkit`）。
vmkit 的 `images/`、`.env` 等本地运行配置不入库；请先按 `vmkit/README.md` 准备 Fedora 45
Cloud 镜像并在本地注册镜像描述。下面的镜像名、路径、重定向端口和登录用户/密钥均为示例，请按
实际构建得到的 `vmkit/images/<name>/image.json` 调整。

1. 用 vmkit 持久实例启动测试 VM。在包含 `images/` 的工作目录（默认是 `vmkit/`）执行：

   ```sh
   python3 vmkit.py doctor --image <name>
   python3 vmkit.py up <name> --name lab1 --memory 3072 --cpus 3 --disk-size 15G \
       --hostfwd 127.0.0.1:22222:22
   python3 vmkit.py inspect lab1 --json
   ```

   `<name>` 是 `images/<name>/image.json` 的本地镜像名。`up` 自动创建独立的 qcow2 覆盖盘，
   `--memory`/`--cpus`/`--disk-size` 覆盖镜像描述中的资源；`--disk-size` 只扩大块设备容量，
   guest 内仍需按第 2 步扩分区和文件系统。`--hostfwd 127.0.0.1:22222:22` 创建 user 网卡并把
   宿主 `127.0.0.1:22222` 转发到 guest 22；`transport: "ssh"` 的镜像会自动保证一条 guest 22
   转发（未显式指定时分配空闲端口），`transport: "serial"` 镜像不带 `--hostfwd` 时默认无网卡。
   使用镜像配置的 SSH 用户/密钥登录（示例镜像中为 `zfsbuild`）并 `sudo`；也可用
   `python3 vmkit.py exec lab1 -- <命令>`、`python3 vmkit.py cp <本地路径> lab1:/tmp/...`
   在宿主侧执行命令和传输文件（串口镜像的 `exec` 走串口 root shell，SSH 镜像以配置用户运行，
   需要 root 时在命令中加 `sudo`）。手工 SSH 示例：`ssh -p 22222 -i <keyfile> zfsbuild@127.0.0.1`。

   - Fedora Cloud 构建器未传 `ssh_keyfile` 时，现在把私钥持久化在输出镜像旁
     `<out_qcow2>.key`（重建成同一路径时复用）；`image.json` 的 `user`/`keyfile` 需指向与镜像
     匹配的密钥，相对路径相对于 `image.json` 所在目录。使用旧版本构建的已有镜像时继续使用原私钥。
   - `up`/`start` 创建的持久实例允许 guest 内重启（`vmkit.py reboot lab1 --timeout 180`）；
     裸 `QemuVM` 仍默认 `no_reboot=True`，guest 执行 `reboot` 会让 QEMU 退出，直接使用 `QemuVM`
     时需要允许重启应显式传 `no_reboot=False`。
   - 保留覆盖盘时用 `python3 vmkit.py stop lab1` / `python3 vmkit.py start lab1`；不再需要时用
     `python3 vmkit.py down lab1`（删除覆盖盘、socket 和状态，保留日志）。
2. 扩容根分区（`growpart /dev/vda 3` + `btrfs filesystem resize max /`），安装 `/usr/local/bin/k3s`
   （示例版本 `v1.38.0-rc1+k3s1`），配置 `/etc/rancher/k3s/config.yaml`：
   `node-name: lab1`、`snapshotter: native`、`selinux: true`、禁用 traefik/servicelb/metrics-server/
   local-storage/coredns；systemd 服务启动 k3s。
3. 离线导入暂停镜像（例如自建最小静态 pause 镜像，tag `docker.io/rancher/mirrored-pause:3.10.2`）与测试
   镜像 `uinput-test:v1`、`uinput-hotplug-test:v1`、节点镜像 `uinput-dra-node:v1`
   （`k3s ctr images import`）。节点镜像只需包含 `uinput-dra-agent/plugin/ctl`；再按
   `docs/DEPLOY.md` §2 把宿主侧安装产物（`bin/uinput-dra-runc`、`deploy/host/install.sh`、
   `deploy/selinux/` 与 `kernel/uinput_dra_handler/`）拷到 VM 的 `/tmp/uinput-dra-host/`。
   启用 full 模块还需在 VM 宿主安装 `dkms` 与匹配运行内核的头文件，例如
   `sudo dnf install dkms kernel-devel-$(uname -r) kernel-devel-matched-$(uname -r)`
   （`gcc`/`make`/`kmod` 如缺失一并安装）。
4. 先在节点手动执行宿主侧安装并重启 k3s：
   `sudo sh /tmp/uinput-dra-host/deploy/host/install.sh --selinux --kernel-module`（不需要 full
   模式时去掉 `--kernel-module`），然后 `sudo systemctl restart k3s`。
5. 部署 `deploy/manifests/{rbac,deviceclass,resourceclaimtemplate,daemonset}.yaml`（包含
   `uinput-dra-agent` 与 `uinput-dra-node` 两个 DaemonSet）。
6. 运行测试：`sudo python3 test/e2e/verify.py`；模块加载后运行
   `sudo python3 test/e2e/verify_module.py`。热插拔测试使用 `uinput-hotplug-test:v1` 的
   `libinput-headless` 验证容器内动态设备识别。`verify_module.py` 会先 `rmmod`，再在宿主手动
   `insmod` 重新加载模块以验证运行中等待旧 Pod 设备注销的行为。

VM 中 `kubectl`/`k3s crictl` 均在 root 下使用；SELinux 为 Fedora 默认 Enforcing。
测试镜像可通过 `test/images/build_image.py` 重建（见 `docs/DEPLOY.md` §2）。

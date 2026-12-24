# 测试资产

测试前按仓库 `README.md` 构建：`make bins` 生成 `bin/`，`make bpf` 生成
`internal/agent/assets/uinput_dra.bpf.o`（`make bins` / `make test` 会自动先构建 BPF 对象）。

- `e2e/verify.py`：端到端测试脚本（在已部署的 k3s 节点上以 root 运行）。覆盖 CDI bundle 字段、
  任意 uid/gid（6001/6002/6003）、uinput/uhid 归属、跨 Pod/宿主隔离、legacy/未知 minor、
  mknod/bind-mount/proc-root 同 rdev 检查、多 claim 去重、清理零残留。
  运行：`sudo python3 test/e2e/verify.py`（需要 `/tmp/uinput-dra-testctl`，即
  `bin/uinput-dra-testctl` 拷贝到宿主；脚本内也会用它检查宿主未知 minor）。
- `e2e/verify_module.py`：可选内核模块 full 模式测试（需宿主预装 `dkms` + 匹配 `kernel-devel` +
  编译器/kmod，且已手动执行 `sudo sh deploy/host/install.sh --kernel-module` 安装并加载模块；
  agent DaemonSet 默认 `handlerIsolation=auto`）。覆盖模块/DKMS 状态、Pod uinput/uhid
  键盘/鼠标 handler 仅 evdev、无 legacy 节点、宿主虚拟设备保留 kbd/sysrq/mousedev、计数器、
  `rmmod` 回 baseline 后 LSM 仍工作、手动重新加载模块时等待旧 Pod 设备注销后才 full。
  运行：`sudo python3 test/e2e/verify_module.py`（同样需要 `/tmp/uinput-dra-testctl`）。
- `images/build_image.py`：把 rootfs 目录打成 `ctr images import` 可导入的 docker-archive tar
  （单个 layer、uid/gid=0、可指定 entrypoint/cmd/env）。
- `hotplug/libudev_mon.c`、`hotplug/libinput_headless.c`：输入热插拔测试客户端（libudev "udev" monitor
  与 libinput udev-basic headless 客户端；打开失败记录错误不崩溃）。在测试机内编译：

  ```sh
  cd test/hotplug
  gcc -O2 -Wall -o libudev-mon libudev_mon.c -ludev
  gcc -O2 -Wall -o libinput-headless libinput_headless.c -linput -ludev
  ```

  与 `uinput-dra-testctl` 一起打包为 `docker.io/library/uinput-hotplug-test:v1`（含 `ldd` 所需共享库
  与 `/usr/share/libinput`），Pod 以非特权 uid 运行 `libinput-headless`，`kubectl exec` 创建
  uinput 设备后日志出现 `LIBINPUT_DEVICE_ADDED`/`LIBINPUT_DEVICE_REMOVED`；宿主设备打开失败
  `LIBINPUT_OPEN_FAIL ... errno=13` 后继续运行。
- `vm/README.md`：VM 测试环境搭建步骤（vmkit Fedora 45 镜像、k3s 1.38、暂停镜像、导入测试镜像、
  SELinux 启用等）。

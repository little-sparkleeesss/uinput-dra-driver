// Command uinput-dra-agent is the node eBPF ownership/access-control agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/klog/v2"

	"uinput-dra-driver/internal/agent"
	"uinput-dra-driver/internal/cliutil"
	"uinput-dra-driver/internal/version"
)

func main() {
	// Internal child mode for the udev hotplug relay.
	if len(os.Args) > 1 && os.Args[1] == "uevent-relay" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "用法：uinput-dra-agent uevent-relay <netns 路径>")
			os.Exit(2)
		}
		os.Exit(agent.RunUeventRelayChild(os.Args[2]))
	}

	cfg := agent.DefaultConfig()
	cfg.Version = version.Version

	klog.InitFlags(nil)
	cliutil.LocalizeKlogFlags()
	flag.StringVar(&cfg.SocketPath, "socket", cfg.SocketPath, "agent 控制 unix socket 路径")
	flag.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "共享状态目录")
	flag.StringVar(&cfg.BPFPinDir, "bpf-pin-dir", cfg.BPFPinDir, "pinned maps/links 的 bpffs 目录")
	flag.StringVar(&cfg.SysfsRoot, "sysfs-root", cfg.SysfsRoot, "sysfs 根目录")
	flag.StringVar(&cfg.ProcRoot, "proc-root", cfg.ProcRoot, "procfs 根目录")
	flag.StringVar(&cfg.BTFPath, "btf-file", cfg.BTFPath, "内核 BTF vmlinux 文件")
	flag.StringVar(&cfg.HostDevDir, "host-dev-dir", cfg.HostDevDir, "宿主 /dev 目录")
	flag.StringVar(&cfg.HostGroupFile, "host-group-file", cfg.HostGroupFile, "宿主 /etc/group 文件")
	flag.StringVar(&cfg.HostUdevDir, "host-udev-dir", cfg.HostUdevDir, "宿主 /run/udev 目录")
	flag.StringVar(&cfg.InputGroupName, "input-group-name", cfg.InputGroupName, "宿主 input 组名")
	flag.StringVar(&cfg.HandlerIsolation, "handler-isolation", cfg.HandlerIsolation, "可选内核模块模式：auto|enabled|disabled")
	flag.StringVar(&cfg.ModuleName, "module-name", cfg.ModuleName, "可选内核模块名")
	flag.StringVar(&cfg.ModuleDevPath, "module-dev", cfg.ModuleDevPath, "可选内核模块控制设备路径")
	flag.BoolVar(&cfg.EnableUeventRelay, "uevent-relay", cfg.EnableUeventRelay, "将宿主 udev 热插拔事件转发到 Pod 网络命名空间")
	flag.DurationVar(&cfg.ReconcileInterval, "reconcile-interval", cfg.ReconcileInterval, "健康/前提轮询间隔")
	podMapSize := flag.Uint("pod-map-size", uint(cfg.PodMapSize), "已登记 Pod 数量上限")
	hidMapSize := flag.Uint("hid-map-size", uint(cfg.HidMapSize), "跟踪的 hid 设备数量上限")
	inputMapSize := flag.Uint("input-map-size", uint(cfg.InputMapSize), "跟踪的 input 设备数量上限")
	minorMapSize := flag.Uint("minor-map-size", uint(cfg.MinorMapSize), "跟踪的 input minor 数量上限")
	showVersion := flag.Bool("version", false, "打印版本并退出")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "用法：%s [选项]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Println(version.Version)
		return
	}
	cfg.PodMapSize = uint32(*podMapSize)
	cfg.HidMapSize = uint32(*hidMapSize)
	cfg.InputMapSize = uint32(*inputMapSize)
	cfg.MinorMapSize = uint32(*minorMapSize)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	a := agent.New(cfg)
	if err := a.Run(ctx); err != nil {
		klog.ErrorS(err, "agent 运行失败退出")
		// Give klog a moment to flush.
		time.Sleep(100 * time.Millisecond)
		os.Exit(1)
	}
}

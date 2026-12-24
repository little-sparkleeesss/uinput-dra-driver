// Command uinput-dra-ctl inspects/controls the local uinput-dra agent.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"uinput-dra-driver/internal/agentapi"
	"uinput-dra-driver/internal/version"
)

func usage() {
	fmt.Fprintf(os.Stderr, `用法：uinput-dra-ctl [--socket PATH] 命令 [参数]

命令：
  status [--json]                    显示 agent 状态（能连上时退出码为 0）
  wait-ready [--timeout SECONDS]     等待 agent 报告就绪
  owners [--json]                    导出内核 minor 归属表
  register --pod-uid U --claim-uid C 登记一个 (pod, claim) 对
  unregister --pod-uid U --claim-uid C
  cleanup-pins [--pin-dir DIR]       删除 pinned 的 BPF links/maps（先停止 agent）
  version
`)
}

func main() {
	socket := agentapi.DefaultSocketPath
	fs := flag.NewFlagSet("uinput-dra-ctl", flag.ExitOnError)
	fs.StringVar(&socket, "socket", socket, "agent 控制 socket 路径")
	fs.Usage = usage
	_ = fs.Parse(os.Args[1:])
	args := fs.Args()
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	cmd := args[0]
	rest := args[1:]
	client := agentapi.NewClient(socket)

	switch cmd {
	case "version":
		fmt.Println(version.Version)
	case "status":
		sub := flag.NewFlagSet("status", flag.ExitOnError)
		asJSON := sub.Bool("json", false, "以 JSON 输出")
		_ = sub.Parse(rest)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := client.Status(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(st)
			return
		}
		fmt.Printf("就绪: %v\n", st.Ready)
		fmt.Printf("版本: %s  模式: %s  bootID: %s\n", st.Version, st.Mode, st.BootID)
		fmt.Printf("内核: %s  bpfLsm=%v btf=%v cgroupV2=%v\n", st.Kernel.Release, st.Kernel.BPFLSM, st.Kernel.BTF, st.Kernel.CgroupV2)
		fmt.Printf("宿主: inputGID=%d uinput=%v uhid=%v input=%v udev=%v\n", st.Host.InputGID, st.Host.DevUinput, st.Host.DevUhid, st.Host.DevInput, st.Host.RunUdev)
		fmt.Printf("handlerIsolation: requested=%s active=%s moduleLoaded=%v reason=%s\n", st.HandlerIsolation.Requested, st.HandlerIsolation.Active, st.HandlerIsolation.ModuleLoaded, st.HandlerIsolation.Reason)
		if len(st.HandlerIsolation.ActiveVTSessions) > 0 {
			fmt.Printf("活动 VT 会话: %v\n", st.HandlerIsolation.ActiveVTSessions)
		}
		fmt.Printf("初始 sweep 完成: %v  已登记 Pod 数: %d\n", st.InitialSweepDone, len(st.RegisteredPods))
		for _, l := range st.Links {
			fmt.Printf("link %-32s attached=%v pinned=%v proto=%d linkID=%d pin=%s err=%s\n", l.Name, l.Attached, l.Pinned, l.ProgramID, l.LinkID, l.PinPath, l.Error)
		}
		for _, r := range st.Reasons {
			fmt.Printf("原因: %s\n", r)
		}
		if !st.Ready {
			os.Exit(1)
		}
	case "wait-ready":
		sub := flag.NewFlagSet("wait-ready", flag.ExitOnError)
		timeout := sub.Float64("timeout", 30, "超时时间（秒）")
		_ = sub.Parse(rest)
		deadline := time.Now().Add(time.Duration(*timeout * float64(time.Second)))
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			st, err := client.Status(ctx)
			cancel()
			if err == nil && st.Ready {
				fmt.Println("就绪")
				return
			}
			if time.Now().After(deadline) {
				if err != nil {
					fmt.Fprintln(os.Stderr, "未就绪：", err)
				} else {
					fmt.Fprintln(os.Stderr, "未就绪：", strings.Join(st.Reasons, "; "))
				}
				os.Exit(1)
			}
			time.Sleep(300 * time.Millisecond)
		}
	case "owners":
		sub := flag.NewFlagSet("owners", flag.ExitOnError)
		asJSON := sub.Bool("json", false, "以 JSON 输出")
		_ = sub.Parse(rest)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		or, err := client.Owners(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(or)
			return
		}
		for _, o := range or.Owners {
			fmt.Printf("minor=%-4d type=%-8s kind=%-7s pod=%s cgroupID=%d inputDev=%#x dev=%#x gen=%d\n", o.Minor, o.NodeType, o.Kind, o.PodUID, o.CreatorCgroupID, o.InputDevPtr, o.DevPtr, o.Gen)
		}
		keys := make([]string, 0, len(or.Stats))
		for k := range or.Stats {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("stat %s=%d\n", k, or.Stats[k])
		}
	case "register", "unregister":
		sub := flag.NewFlagSet(cmd, flag.ExitOnError)
		pod := sub.String("pod-uid", "", "Pod UID")
		claim := sub.String("claim-uid", "", "claim UID")
		_ = sub.Parse(rest)
		if *pod == "" || *claim == "" {
			fmt.Fprintln(os.Stderr, "register/unregister 需要提供 --pod-uid 和 --claim-uid")
			os.Exit(2)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var out any
		var err error
		if cmd == "register" {
			out, err = client.Register(ctx, *pod, *claim)
		} else {
			out, err = client.Unregister(ctx, *pod, *claim)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	case "cleanup-pins":
		sub := flag.NewFlagSet("cleanup-pins", flag.ExitOnError)
		pinDir := sub.String("pin-dir", "/sys/fs/bpf/uinput-dra", "bpffs pin 目录")
		_ = sub.Parse(rest)
		if err := os.RemoveAll(*pinDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("已删除", *pinDir)
	default:
		usage()
		os.Exit(2)
	}
}

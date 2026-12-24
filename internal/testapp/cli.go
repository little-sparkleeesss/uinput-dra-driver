package testapp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"uinput-dra-driver/internal/version"
)

// CreateResult is the JSON result of create-uinput / create-uhid.
type CreateResult struct {
	OK         bool   `json:"ok"`
	Action     string `json:"action"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Node       string `json:"node"`
	Minor      int    `json:"minor"`
	Major      int    `json:"major"`
	InputName  string `json:"inputName"`
	Syspath    string `json:"syspath"`
	Discovered bool   `json:"discovered"`
	Uniq       string `json:"uniq,omitempty"`
	Phys       string `json:"phys,omitempty"`
}

// ErrorResult is emitted for failed operations and usage errors.
type ErrorResult struct {
	OK        bool   `json:"ok"`
	Action    string `json:"action"`
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Path      string `json:"path,omitempty"`
	Error     string `json:"error"`
	Errno     int    `json:"errno"`
	ErrnoNum  int    `json:"errnoNum"`
	ErrnoName string `json:"errnoName"`
}

// SleepResult is the JSON result of the sleep subcommand.
type SleepResult struct {
	OK     bool   `json:"ok"`
	Action string `json:"action"`
	Ms     int    `json:"ms"`
}

// VersionResult is the JSON result of the version subcommand.
type VersionResult struct {
	OK      bool   `json:"ok"`
	Action  string `json:"action"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

const defaultNoHoldWaitMs = 2000

// defaultDeviceName builds a default device name that is unique across both
// processes and containers sharing host PID namespaces: the PID alone can
// collide when two Pods run in separate PID namespaces, so a random suffix is
// appended.
func defaultDeviceName() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("testctl-%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
	}
	return fmt.Sprintf("testctl-%d-%d", os.Getpid(), time.Now().UnixNano())
}

type cli struct {
	stdout io.Writer
	stderr io.Writer
}

func (c *cli) emit(v any) bool {
	enc := json.NewEncoder(c.stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(c.stderr, "testctl: 写出 JSON 输出失败：%v\n", err)
		return false
	}
	return true
}

func (c *cli) usageError(action, msg string) int {
	c.emit(ErrorResult{OK: false, Action: action, Error: msg})
	fmt.Fprintf(c.stderr, "testctl: %s\n", msg)
	return 2
}

func (c *cli) newFlagSet(name string) (*flag.FlagSet, *strings.Builder) {
	var buf strings.Builder
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(&buf)
	fs.Usage = func() {}
	return fs, &buf
}

func (c *cli) parseFlags(fs *flag.FlagSet, buf *strings.Builder, action string, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			c.printUsage()
			return 0, false
		}
		msg := err.Error()
		if extra := strings.TrimSpace(buf.String()); extra != "" && !strings.Contains(msg, extra) {
			fmt.Fprintln(c.stderr, extra)
		}
		return c.usageError(action, msg), false
	}
	if fs.NArg() != 0 {
		return c.usageError(action, fmt.Sprintf("多余的参数 %q", fs.Arg(0))), false
	}
	return 0, true
}

func resolveFlagsFlag(flagsVal, modeVal string) string {
	if flagsVal != "" {
		return flagsVal
	}
	if modeVal != "" {
		return modeVal
	}
	return "rw"
}

// Run executes one testctl invocation and returns the process exit code:
// 0 success, 1 operation denied/failed, 2 usage or internal error.
func Run(args []string, stdout, stderr io.Writer) int {
	c := &cli{stdout: stdout, stderr: stderr}
	if len(args) == 0 {
		return c.usageError("usage", "缺少子命令")
	}
	switch args[0] {
	case "create-uinput":
		return c.runCreate(args[1:], false)
	case "create-uhid":
		return c.runCreate(args[1:], true)
	case "open":
		return c.runOpen(args[1:])
	case "probe":
		return c.runProbe(args[1:])
	case "mknod-open":
		return c.runMknodOpen(args[1:])
	case "bind-mount-open":
		return c.runBindMountOpen(args[1:])
	case "info":
		return c.runInfo(args[1:])
	case "sleep":
		return c.runSleep(args[1:])
	case "write-keys":
		return c.runWrite(args[1:], true)
	case "write-events":
		return c.runWrite(args[1:], false)
	case "version", "--version", "-version":
		return c.runVersion(args[1:])
	case "-h", "--help", "help":
		c.printUsage()
		return 0
	default:
		return c.usageError("usage", fmt.Sprintf("未知子命令 %q", args[0]))
	}
}

func (c *cli) printUsage() {
	fmt.Fprint(c.stderr, `用法：uinput-dra-testctl <命令> [选项]

命令：
  create-uinput   [--name N] [--kind keyboard|mouse|gamepad|touch] [--hold] [--hold-ms N]
                  [--set-phys STR] [--set-uniq STR] [--vendor N] [--product N]
  create-uhid     [--name N] [--kind keyboard|mouse|gamepad|touch] [--hold] [--hold-ms N]
                  [--set-phys STR] [--set-uniq STR] [--vendor N] [--product N]
  open            --path P [--flags rw|ro] [--hold-ms N]
  probe           --dir DIR [--flags rw|ro] [--all] [--list-only]
  mknod-open      --major N --minor N [--path P] [--tmpdir DIR] [--flags rw|ro]
  bind-mount-open --src P --dir DIR [--flags rw|ro]
  write-keys      --path P --key KEY_A [--count N] [--interval-ms N]
  write-events    --path P --kind keyboard|mouse [--count N] [--interval-ms N]
  info
  sleep           --ms N
  version

所有命令均在 stdout 每行输出一个 JSON 对象；诊断信息输出到 stderr。
退出码：0 成功，1 操作被拒绝/失败，2 用法或内部错误。
`)
}

func (c *cli) runCreate(args []string, uhid bool) int {
	action := "create-uinput"
	if uhid {
		action = "create-uhid"
	}
	fs, buf := c.newFlagSet(action)
	name := fs.String("name", "", "设备名（默认 testctl-<pid>-<rand>）")
	kindStr := fs.String("kind", string(KindKeyboard), "keyboard|mouse|gamepad|touch")
	hold := fs.Bool("hold", false, "保持设备直到收到 SIGTERM/SIGINT")
	holdMs := fs.Int("hold-ms", -1, "保持时长（毫秒）")
	setUniq := fs.String("set-uniq", "", "uniq 元数据值")
	setPhys := fs.String("set-phys", "", "phys 元数据值")
	vendor := fs.Uint64("vendor", 0x1234, "USB 厂商 ID")
	product := fs.Uint64("product", 0x5678, "USB 产品 ID")
	devVersion := fs.Uint64("version", 1, "设备版本")
	bus := fs.Uint64("bus", BusUSB, "总线类型（3=USB，6=virtual）")
	sysfsRoot := fs.String("sysfs-root", "/sys", "sysfs 挂载点")
	discoverTimeoutMs := fs.Int("discover-timeout-ms", 5000, "等待 evdev 节点的最长时间")
	devInputDir := fs.String("dev-input-dir", "/dev/input", "输出 node 字段时使用的设备节点目录")
	destroyOnExit := fs.Bool("destroy-on-exit", true, "退出 hold 时发送 UHID_DESTROY")
	destroyFlag := fs.Bool("destroy", true, "退出 hold 时发送 UHID_DESTROY（别名）")
	if code, ok := c.parseFlags(fs, buf, action, args); !ok {
		return code
	}

	kind, err := ParseKind(*kindStr)
	if err != nil {
		return c.usageError(action, err.Error())
	}
	devName := *name
	if devName == "" {
		devName = defaultDeviceName()
	}
	if *holdMs < -1 {
		return c.usageError(action, "hold-ms 必须 >= 0（或省略）")
	}
	if *discoverTimeoutMs < 1 {
		return c.usageError(action, "discover-timeout-ms 必须 >= 1")
	}
	if strings.TrimSpace(*devInputDir) == "" {
		return c.usageError(action, "dev-input-dir 不能为空")
	}
	if *bus > 0xffff {
		return c.usageError(action, "bus 超出范围（0..65535）")
	}
	if uhid {
		if len(devName) >= UhidNameMax {
			return c.usageError(action, fmt.Sprintf("name 过长（%d 字节；最大 %d）", len(devName), UhidNameMax-1))
		}
		if len(*setPhys) >= UhidPhysMax {
			return c.usageError(action, fmt.Sprintf("set-phys 过长（%d 字节；最大 %d）", len(*setPhys), UhidPhysMax-1))
		}
		if len(*setUniq) >= UhidUniqMax {
			return c.usageError(action, fmt.Sprintf("set-uniq 过长（%d 字节；最大 %d）", len(*setUniq), UhidUniqMax-1))
		}
		if *vendor > 0xffffffff || *product > 0xffffffff || *devVersion > 0xffffffff {
			return c.usageError(action, "uhid 的 vendor/product/version 必须能放入 32 位")
		}
	} else {
		if len(devName) >= UinputMaxNameSize {
			return c.usageError(action, fmt.Sprintf("name 过长（%d 字节；最大 %d）", len(devName), UinputMaxNameSize-1))
		}
		if len(*setPhys) >= UinputMaxPhysSize {
			return c.usageError(action, fmt.Sprintf("set-phys 过长（%d 字节；最大 %d）", len(*setPhys), UinputMaxPhysSize-1))
		}
		if *vendor > 0xffff || *product > 0xffff || *devVersion > 0xffff {
			return c.usageError(action, "uinput input_id 的 vendor/product/version 必须能放入 16 位")
		}
		if *setUniq != "" {
			fmt.Fprintln(c.stderr, "testctl: 提示：uinput 没有 uniq 元数据 ioctl；忽略 --set-uniq")
		}
	}
	// Snapshot existing event nodes before creating the device so we can
	// identify the newly created one even with duplicate names/metadata.
	snap, snapErr := GetEventSnapshot(*sysfsRoot)
	sysfsUnavailable := snapErr != nil
	var before *EventSnapshot
	if snapErr == nil {
		before = &snap
	}

	var (
		inputName  string
		cleanup    func() error
		cleanupErr error
	)
	if uhid {
		opts := CreateUhidOptions{
			Name:    devName,
			Kind:    kind,
			Phys:    *setPhys,
			Uniq:    *setUniq,
			Bus:     uint16(*bus),
			Vendor:  uint32(*vendor),
			Product: uint32(*product),
			Version: uint32(*devVersion),
		}
		dev, cerr := CreateUhid(opts)
		if cerr != nil {
			c.emit(ErrorResult{
				OK: false, Action: action, Kind: string(kind), Name: devName,
				Error: cerr.Error(), Errno: ErrnoNum(cerr), ErrnoNum: ErrnoNum(cerr), ErrnoName: ErrnoName(cerr),
			})
			return 1
		}
		destroy := *destroyOnExit && *destroyFlag
		if destroy {
			cleanup = dev.Destroy
		} else {
			cleanup = dev.Close
		}
	} else {
		opts := CreateUinputOptions{
			Name:    devName,
			Kind:    kind,
			Phys:    *setPhys,
			Vendor:  uint16(*vendor),
			Product: uint16(*product),
			Version: uint16(*devVersion),
			BusType: uint16(*bus),
		}
		dev, cerr := CreateUinput(opts)
		if cerr != nil {
			c.emit(ErrorResult{
				OK: false, Action: action, Kind: string(kind), Name: devName,
				Error: cerr.Error(), Errno: ErrnoNum(cerr), ErrnoNum: ErrnoNum(cerr), ErrnoName: ErrnoName(cerr),
			})
			return 1
		}
		cleanup = dev.Destroy
		inputName = dev.InputName
	}

	// Signal handling is installed after creation; fd close on process exit
	// also destroys the device, so we never leak devices on fatal signals.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	var node EventNode
	var discErr error
	if sysfsUnavailable {
		discErr = fmt.Errorf("%w: %v", ErrSysfsUnavailable, snapErr)
	} else {
		dopts := DiscoverOptions{
			SysfsRoot: *sysfsRoot,
			InputName: inputName,
			Name:      devName,
			Uniq:      *setUniq,
			Phys:      *setPhys,
			Before:    before,
			Timeout:   time.Duration(*discoverTimeoutMs) * time.Millisecond,
		}
		node, discErr = DiscoverEventNode(dopts)
	}

	if discErr != nil && !errors.Is(discErr, ErrSysfsUnavailable) {
		cleanupErr = cleanup()
		if cleanupErr != nil {
			fmt.Fprintf(c.stderr, "testctl: 探测失败后的清理出错：%v\n", cleanupErr)
		}
		c.emit(ErrorResult{
			OK: false, Action: action, Kind: string(kind), Name: devName,
			Error: "探测 evdev 节点：" + discErr.Error(),
		})
		return 1
	}

	res := CreateResult{
		OK:     true,
		Action: action,
		Kind:   string(kind),
		Name:   devName,
		Major:  13,
		Minor:  -1,
		Uniq:   *setUniq,
		Phys:   *setPhys,
	}
	if discErr != nil {
		// /sys is not readable: creation itself succeeded, report node unknown.
		res.InputName = inputName
		fmt.Fprintf(c.stderr, "testctl: sysfs 探测不可用：%v\n", discErr)
	} else {
		res.Discovered = true
		res.Node = EventNodePath(*devInputDir, node.EventName)
		res.InputName = node.InputName
		if res.InputName == "" {
			res.InputName = inputName
		}
		res.Syspath = node.DeviceDir
		if node.Major >= 0 {
			res.Major = node.Major
		}
		res.Minor = node.Minor
	}
	if !c.emit(res) {
		_ = cleanup()
		return 2
	}

	sig := waitForHold(*hold, *holdMs, defaultNoHoldWaitMs, sigCh)
	if sig != nil {
		fmt.Fprintf(c.stderr, "testctl: 收到 %v，正在销毁设备 %q\n", sig, devName)
	}
	if err := cleanup(); err != nil {
		fmt.Fprintf(c.stderr, "testctl: 清理出错：%v\n", err)
	}
	return 0
}

func waitForHold(hold bool, holdMs, defaultMs int, sigCh <-chan os.Signal) os.Signal {
	if holdMs >= 0 {
		if holdMs == 0 {
			return nil
		}
		t := time.NewTimer(time.Duration(holdMs) * time.Millisecond)
		defer t.Stop()
		select {
		case s := <-sigCh:
			return s
		case <-t.C:
			return nil
		}
	}
	if hold {
		return <-sigCh
	}
	t := time.NewTimer(time.Duration(defaultMs) * time.Millisecond)
	defer t.Stop()
	select {
	case s := <-sigCh:
		return s
	case <-t.C:
		return nil
	}
}

func (c *cli) runOpen(args []string) int {
	fs, buf := c.newFlagSet("open")
	path := fs.String("path", "", "待打开路径")
	flagsVal := fs.String("flags", "", "rw 或 ro")
	modeVal := fs.String("mode", "", "rw 或 ro（--flags 的别名）")
	holdMs := fs.Int("hold-ms", 0, "保持 fd 打开 N 毫秒")
	if code, ok := c.parseFlags(fs, buf, "open", args); !ok {
		return code
	}
	if *path == "" {
		return c.usageError("open", "必须提供 --path")
	}
	if *holdMs < 0 {
		return c.usageError("open", "--hold-ms 必须 >= 0")
	}
	mode, err := ParseOpenMode(resolveFlagsFlag(*flagsVal, *modeVal))
	if err != nil {
		return c.usageError("open", err.Error())
	}
	res := OpenDevice(*path, mode, time.Duration(*holdMs)*time.Millisecond)
	if !c.emit(res) {
		return 2
	}
	if res.Opened {
		return 0
	}
	return 1
}

func (c *cli) runProbe(args []string) int {
	fs, buf := c.newFlagSet("probe")
	dir := fs.String("dir", "/dev/input", "待探测目录")
	flagsVal := fs.String("flags", "", "rw 或 ro")
	modeVal := fs.String("mode", "", "rw 或 ro（--flags 的别名）")
	all := fs.Bool("all", false, "同时包含 mouse*、mice 和 js*")
	listOnly := fs.Bool("list-only", false, "只列出条目，不打开")
	if code, ok := c.parseFlags(fs, buf, "probe", args); !ok {
		return code
	}
	mode, err := ParseOpenMode(resolveFlagsFlag(*flagsVal, *modeVal))
	if err != nil {
		return c.usageError("probe", err.Error())
	}
	res := ProbeDir(ProbeOptions{Dir: *dir, Flags: mode.Canonical, All: *all, ListOnly: *listOnly})
	if !c.emit(res) {
		return 2
	}
	if res.OK {
		return 0
	}
	return 1
}

func parseNonNegativeInt(action, name string, v int) error {
	if v < 0 {
		return fmtErrorf("--%s 必须 >= 0", name)
	}
	return nil
}

func (c *cli) runMknodOpen(args []string) int {
	fs, buf := c.newFlagSet("mknod-open")
	major := fs.Int("major", 13, "设备 major")
	minor := fs.Int("minor", -1, "设备 minor（必填）")
	path := fs.String("path", "", "节点路径（默认 <tmpdir>/testctl-input-<minor>）")
	tmpdir := fs.String("tmpdir", "/tmp", "默认路径使用的临时目录")
	flagsVal := fs.String("flags", "", "rw 或 ro")
	modeVal := fs.String("mode", "", "rw 或 ro（--flags 的别名）")
	holdMs := fs.Int("hold-ms", 0, "保持 fd 打开 N 毫秒")
	if code, ok := c.parseFlags(fs, buf, "mknod-open", args); !ok {
		return code
	}
	if *minor < 0 {
		return c.usageError("mknod-open", "必须提供 --minor 且 >= 0")
	}
	if *major < 0 || *major > 0xfffff {
		return c.usageError("mknod-open", "--major 必须在 0..0xfffff 范围内")
	}
	if *minor > 0xfffff {
		return c.usageError("mknod-open", "--minor 必须在 0..0xfffff 范围内")
	}
	if *holdMs < 0 {
		return c.usageError("mknod-open", "--hold-ms 必须 >= 0")
	}
	if *path == "" && strings.TrimSpace(*tmpdir) == "" {
		return c.usageError("mknod-open", "--tmpdir 不能为空")
	}
	mode, err := ParseOpenMode(resolveFlagsFlag(*flagsVal, *modeVal))
	if err != nil {
		return c.usageError("mknod-open", err.Error())
	}
	res := MknodOpen(MknodOpenOptions{
		Major:  *major,
		Minor:  *minor,
		Path:   *path,
		TmpDir: *tmpdir,
		Flags:  mode.Canonical,
		HoldMs: *holdMs,
	})
	if !c.emit(res) {
		return 2
	}
	if res.Opened {
		return 0
	}
	return 1
}

func (c *cli) runBindMountOpen(args []string) int {
	fs, buf := c.newFlagSet("bind-mount-open")
	src := fs.String("src", "", "要 bind mount 的源路径")
	dir := fs.String("dir", "", "临时挂载目标所在目录")
	flagsVal := fs.String("flags", "", "rw 或 ro")
	modeVal := fs.String("mode", "", "rw 或 ro（--flags 的别名）")
	holdMs := fs.Int("hold-ms", 0, "保持 fd 打开 N 毫秒")
	if code, ok := c.parseFlags(fs, buf, "bind-mount-open", args); !ok {
		return code
	}
	if *src == "" {
		return c.usageError("bind-mount-open", "必须提供 --src")
	}
	if *holdMs < 0 {
		return c.usageError("bind-mount-open", "--hold-ms 必须 >= 0")
	}
	mode, err := ParseOpenMode(resolveFlagsFlag(*flagsVal, *modeVal))
	if err != nil {
		return c.usageError("bind-mount-open", err.Error())
	}
	res := BindMountOpen(BindMountOpenOptions{
		Src:    *src,
		Dir:    *dir,
		Flags:  mode.Canonical,
		HoldMs: *holdMs,
	})
	if !c.emit(res) {
		return 2
	}
	if res.Opened {
		return 0
	}
	return 1
}

func (c *cli) runInfo(args []string) int {
	fs, buf := c.newFlagSet("info")
	if code, ok := c.parseFlags(fs, buf, "info", args); !ok {
		return code
	}
	if !c.emit(ReadSelfInfo()) {
		return 2
	}
	return 0
}

func (c *cli) runSleep(args []string) int {
	fs, buf := c.newFlagSet("sleep")
	ms := fs.Int("ms", 0, "休眠毫秒数")
	if code, ok := c.parseFlags(fs, buf, "sleep", args); !ok {
		return code
	}
	if err := parseNonNegativeInt("sleep", "ms", *ms); err != nil {
		return c.usageError("sleep", err.Error())
	}
	if *ms > 0 {
		time.Sleep(time.Duration(*ms) * time.Millisecond)
	}
	if !c.emit(SleepResult{OK: true, Action: "sleep", Ms: *ms}) {
		return 2
	}
	return 0
}

func (c *cli) runWrite(args []string, keysOnly bool) int {
	action := "write-events"
	if keysOnly {
		action = "write-keys"
	}
	fs, buf := c.newFlagSet(action)
	path := fs.String("path", "", "目标路径（evdev event 节点）")
	kindStr := fs.String("kind", string(KindKeyboard), "keyboard|mouse")
	count := fs.Int("count", 1, "按压/移动循环次数")
	intervalMs := fs.Int("interval-ms", 50, "事件间隔（毫秒）")
	keyStr := fs.String("key", "KEY_A", "按键名或键码（仅 keyboard）")
	if code, ok := c.parseFlags(fs, buf, action, args); !ok {
		return code
	}
	if *path == "" {
		return c.usageError(action, "必须提供 --path")
	}
	if *count < 0 {
		return c.usageError(action, "--count 必须 >= 0")
	}
	if *intervalMs < 0 {
		return c.usageError(action, "--interval-ms 必须 >= 0")
	}
	kind, err := ParseKind(*kindStr)
	if err != nil {
		return c.usageError(action, err.Error())
	}
	if kind != KindKeyboard && kind != KindMouse {
		return c.usageError(action, fmt.Sprintf("不支持的 kind %q（需要 keyboard|mouse）", *kindStr))
	}
	var (
		keyCode uint16
		keyName string
	)
	if kind == KindKeyboard {
		keyCode, keyName, err = ParseKey(*keyStr)
		if err != nil {
			return c.usageError(action, err.Error())
		}
	}
	res := WriteEvents(WriteEventsOptions{
		Path:       *path,
		Kind:       kind,
		Key:        keyCode,
		KeyName:    keyName,
		Count:      *count,
		IntervalMs: *intervalMs,
		Action:     action,
	})
	if !c.emit(res) {
		return 2
	}
	if res.OK {
		return 0
	}
	return 1
}

func (c *cli) runVersion(args []string) int {
	fs, buf := c.newFlagSet("version")
	if code, ok := c.parseFlags(fs, buf, "version", args); !ok {
		return code
	}
	if !c.emit(VersionResult{OK: true, Action: "version", Name: "uinput-dra-testctl", Version: version.Version}) {
		return 2
	}
	return 0
}
